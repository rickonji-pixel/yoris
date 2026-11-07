package harness

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"syscall"
)

// maxRegistryBytes 同时约束读取与写入：超过它的 registry 会被拒绝而不是截断解析。
const maxRegistryBytes = 1024 * 1024

// Installed 是 registry.json 中每个插件的最小状态；manifest 始终以磁盘文件为准。
type Installed struct {
	Enabled bool           `json:"enabled"`
	Config  map[string]any `json:"config"`
}
type Registry struct {
	Plugins map[string]Installed `json:"plugins"`
}

// Store 把 workspace（相对路径基准）与 home（registry 与插件安装位置）都保存为绝对路径。
type Store struct{ Workspace, Home string }
type Plugin struct {
	Manifest Manifest       `json:"manifest"`
	Enabled  bool           `json:"enabled"`
	Config   map[string]any `json:"config"`
}

// Binding 是模型侧工具名（插件__工具）解析后的执行绑定。
type Binding struct {
	PluginID string
	Tool     Tool
}

// NewStore 将 workspace/home 绝对化；home 为空时回落到 <workspace>/.harness。
func NewStore(workspace, home string) (*Store, error) {
	w, err := filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	if home == "" {
		home = filepath.Join(w, ".harness")
	}
	h, err := filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	return &Store{Workspace: w, Home: h}, nil
}

// PluginDir 返回插件的安装目录；id 已由调用方用 validName 校验，避免路径穿越。
func (s *Store) PluginDir(id string) string { return filepath.Join(s.Home, "plugins", id) }

// load 读取 registry.json；文件不存在视为空注册表，损坏则整体失败而不静默丢弃插件。
func (s *Store) load() (Registry, error) {
	r := Registry{Plugins: map[string]Installed{}}
	data, err := os.ReadFile(filepath.Join(s.Home, "registry.json"))
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return r, err
	}

	if len(data) > maxRegistryBytes {
		return r, fmt.Errorf("registry too large")
	}

	// 严格解码：重复 key、未知字段都会被拒绝，避免手工编辑引入歧义。
	if err = DecodeStrict(data, &r); err != nil {
		return r, fmt.Errorf("corrupt registry: %w", err)
	}
	if r.Plugins == nil {
		return r, fmt.Errorf("corrupt registry: missing plugins")
	}

	// id 会拼进 plugins/<id> 路径，非法字符必须在这里拦下，防止目录穿越。
	for id := range r.Plugins {
		if !validName(id) {
			return r, fmt.Errorf("corrupt registry: invalid id")
		}
	}
	return r, nil
}

// mutate 是所有写入的唯一入口：加文件锁、读-改-写，再以临时文件 + rename 原子落盘。
func (s *Store) mutate(fn func(*Registry) error) error {
	if err := os.MkdirAll(s.Home, 0700); err != nil {
		return err
	}

	// flock 用非阻塞独占模式：并发写直接报 busy 让调用方重试，避免长时间互相等待。
	lock, err := os.OpenFile(filepath.Join(s.Home, "registry.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("registry busy, retry shortly")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	r, err := s.load()
	if err != nil {
		return err
	}
	if err = fn(&r); err != nil {
		return err
	}

	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	// 写前也检查大小，避免写入一份之后自己都读不出来的 registry。
	if len(data) > maxRegistryBytes {
		return fmt.Errorf("registry too large: %d bytes exceeds %d-byte limit", len(data), maxRegistryBytes)
	}

	// 同目录临时文件 + fsync + rename：读者要么看到旧文件，要么看到完整新文件。
	tmp, err := os.CreateTemp(s.Home, "registry-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(s.Home, "registry.json"))
}

// Install 把源目录复制进 <home>/plugins/<id> 并登记为 disabled；已存在时绝不覆盖。
func (s *Store) Install(source string) (string, error) {
	source, err := filepath.Abs(source)
	if err != nil {
		return "", err
	}

	// 用 Lstat 而非 Stat：源目录本身是符号链接时直接拒绝，避免复制链接指向的任意目录。
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("source must be a real plugin directory")
	}

	m, err := ReadManifest(source)
	if err != nil {
		return "", err
	}

	// Installing an ancestor of our state would recursively copy the staging area.
	// Rel 不转义说明 Home 位于 source 之内，复制会把安装目录自己套进去，必须拒绝。
	rel, _ := filepath.Rel(source, s.Home)
	if !escapes(rel) {
		return "", fmt.Errorf("plugin source must not contain harness state")
	}

	var installedPath string
	err = s.mutate(func(r *Registry) error {
		if _, ok := r.Plugins[m.ID]; ok {
			return fmt.Errorf("plugin %s already installed; no overwrite", m.ID)
		}

		parent := filepath.Join(s.Home, "plugins")
		if err := os.MkdirAll(parent, 0700); err != nil {
			return err
		}
		dest := s.PluginDir(m.ID)
		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			return fmt.Errorf("plugin destination already exists")
		}

		// 先复制到隐藏临时目录，成功后再 rename；中途失败不会留下半装状态。
		tmp, err := os.MkdirTemp(parent, ".install-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if err = copyPlugin(source, tmp); err != nil {
			return err
		}

		// 复制后重读 manifest 并与安装前对比：源在复制过程中被改动则要求重试。
		copied, err := ReadManifest(tmp)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(m, copied) {
			return fmt.Errorf("plugin manifest changed during copy; retry from a stable source")
		}
		if err = os.Rename(tmp, dest); err != nil {
			return err
		}
		r.Plugins[m.ID] = Installed{Config: m.DefaultConfig, Enabled: false}
		installedPath = dest
		return nil
	})
	// registry 写入失败时回滚已落位的目录，避免磁盘上留下没人登记的插件代码。
	if err != nil && installedPath != "" {
		os.RemoveAll(installedPath)
	}
	return m.ID, err
}

// copyPlugin 递归复制插件目录，并施加路径、文件类型、文件数与总大小限制。
func copyPlugin(src, dst string) error {
	var total int64
	count := 0
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return err
		}

		// 只允许普通文件和目录：符号链接或设备/FIFO 会把插件之外的内容带进来。
		if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) {
			return fmt.Errorf("symlinks/special files not allowed: %s", path)
		}

		rel, err := filepath.Rel(src, path)
		if err != nil || escapes(rel) {
			return fmt.Errorf("invalid plugin path")
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0700)
		}

		// 复制前先按条目数与声明大小做一次配额判断；真实字节数在下面再兜底。
		count++
		if count > 256 || info.Size() > 4*1024*1024-total {
			return fmt.Errorf("plugin exceeds 256 files / 4 MiB")
		}

		in, err := os.Open(path)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			in.Close()
			return err
		}
		// 多读 1 字节用于判断是否越过剩余配额（文件大小可能在校验后被改动）。
		n, err := io.Copy(out, io.LimitReader(in, 4*1024*1024-total+1))
		closeErr := out.Close()
		in.Close()
		total += n
		if err != nil {
			return err
		}
		if total > 4*1024*1024 {
			return fmt.Errorf("plugin exceeds 256 files / 4 MiB")
		}
		return closeErr
	})
}

// Get 组装插件运行时视图：registry 提供 enabled/config，manifest 每次都从磁盘重读。
func (s *Store) Get(id string) (Plugin, error) {
	if !validName(id) {
		return Plugin{}, fmt.Errorf("invalid plugin id")
	}

	r, err := s.load()
	if err != nil {
		return Plugin{}, err
	}
	i, ok := r.Plugins[id]
	if !ok {
		return Plugin{}, fmt.Errorf("plugin %s not installed", id)
	}

	m, err := ReadManifest(s.PluginDir(id))
	if err != nil {
		return Plugin{}, err
	}
	// 目录名与 manifest id 不一致说明磁盘被手工改过，直接拒绝以免工具归属错乱。
	if m.ID != id {
		return Plugin{}, fmt.Errorf("installed manifest id mismatch")
	}

	// Apply the same normalization on every read, including the approval recheck.
	// Missing required fields remain allowed while configuring a disabled plugin.
	// requireAll=false：禁用状态下允许配置不完整，真正执行前还会再做一次完整校验。
	if err = m.ConfigSchema.Validate(i.Config, false); err != nil {
		return Plugin{}, fmt.Errorf("plugin %s config: %w", id, err)
	}
	return Plugin{Manifest: m, Enabled: i.Enabled, Config: i.Config}, nil
}

// List 按 id 排序返回全部插件；任一插件不可加载时整体失败，避免静默丢工具。
func (s *Store) List() ([]Plugin, error) {
	r, err := s.load()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(r.Plugins))
	for id := range r.Plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := []Plugin{}
	for _, id := range ids {
		p, err := s.Get(id)
		if err != nil {
			return nil, fmt.Errorf("plugin %s cannot load: %w; disable it to isolate its tools", id, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// Enable 切换启用状态；启用前用 requireAll=true 校验配置，缺必填项则拒绝启用。
func (s *Store) Enable(id string, enabled bool) error {
	return s.mutate(func(r *Registry) error {
		i, ok := r.Plugins[id]
		if !ok {
			return fmt.Errorf("plugin not installed: %s", id)
		}
		if enabled {
			m, err := ReadManifest(s.PluginDir(id))
			if err != nil {
				return err
			}
			if err = m.ConfigSchema.Validate(i.Config, true); err != nil {
				return err
			}
		}
		i.Enabled = enabled
		r.Plugins[id] = i
		return nil
	})
}

// Configure 写入单个配置项；禁用时允许配置不完整，已启用时要求始终满足 schema。
func (s *Store) Configure(id, key string, value any) error {
	return s.mutate(func(r *Registry) error {
		i, ok := r.Plugins[id]
		if !ok {
			return fmt.Errorf("plugin not installed: %s", id)
		}
		m, err := ReadManifest(s.PluginDir(id))
		if err != nil {
			return err
		}
		if i.Config == nil {
			i.Config = map[string]any{}
		}
		i.Config[key] = value

		// Partial config is allowed while disabled so required fields can be filled one by one.
		// 用 i.Enabled 作为 requireAll 开关：启用中的插件不允许出现不完整配置。
		if err = m.ConfigSchema.Validate(i.Config, i.Enabled); err != nil {
			return err
		}
		r.Plugins[id] = i
		return nil
	})
}

// Tools 返回所有已启用插件的工具绑定，命名规则为 插件__工具。
func (s *Store) Tools() (map[string]Binding, error) {
	r, err := s.load()
	if err != nil {
		return nil, err
	}

	bindings := map[string]Binding{}
	for id, installed := range r.Plugins {
		// Disabled code is not part of runtime discovery, even if its files broke.
		// 禁用插件即使文件损坏也不影响运行，因此先跳过再做加载。
		if !installed.Enabled {
			continue
		}

		p, err := s.Get(id)
		if err != nil {
			return nil, fmt.Errorf("enabled plugin %s cannot load: %w; disable it to isolate its tools", id, err)
		}
		if err = p.Manifest.ConfigSchema.Validate(p.Config, true); err != nil {
			return nil, fmt.Errorf("%s config: %w", p.Manifest.ID, err)
		}

		// validName 禁止 "__"，因此该前缀可以无歧义地拆回插件与工具名。
		for _, t := range p.Manifest.Tools {
			bindings[p.Manifest.ID+"__"+t.Name] = Binding{PluginID: p.Manifest.ID, Tool: t}
		}
	}
	return bindings, nil
}
