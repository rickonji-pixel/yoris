package webapp

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
)

// 上传上限略大于解压上限：ZIP 允许压缩后稍大（元数据），解压后仍受 4 MiB 约束。
const maxPluginBytes = 4 * 1024 * 1024
const maxUploadBytes = 6 * 1024 * 1024

// preview 是一次已解压但尚未安装的导入：目录与 manifest 只保留 10 分钟。
type preview struct {
	dir      string
	manifest harness.Manifest
	expires  time.Time
}

// macMetadata 过滤 macOS 打包产生的元数据条目，它们不属于插件内容。
func macMetadata(name string) bool {
	return strings.HasPrefix(name, "__MACOSX/") || path.Base(name) == ".DS_Store"
}

// extractZIP 是导入的第一阶段：把 ZIP 安全解压到 dest 并返回校验过的 manifest，不写 registry。
func extractZIP(data []byte, dest string) (harness.Manifest, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return harness.Manifest{}, fmt.Errorf("invalid ZIP: %w", err)
	}

	// 条目数限制在 1..256，与插件安装的文件数上限保持一致。
	if len(z.File) == 0 || len(z.File) > 256 {
		return harness.Manifest{}, fmt.Errorf("ZIP must contain 1..256 entries")
	}

	// 先定位唯一的 plugin.json：多个 manifest 意味着一个包想塞多个插件，直接拒绝。
	prefix := ""
	manifests := 0
	for _, f := range z.File {
		if macMetadata(f.Name) {
			continue
		}
		if path.Base(f.Name) == "plugin.json" && !f.FileInfo().IsDir() {
			manifests++
			prefix = strings.TrimSuffix(f.Name, "plugin.json")
		}
	}
	if manifests != 1 {
		return harness.Manifest{}, fmt.Errorf("ZIP must contain exactly one plugin.json")
	}
	// manifest 只能位于 ZIP 根目录，或唯一一层外层目录内。
	if strings.Count(strings.TrimSuffix(prefix, "/"), "/") > 0 {
		return harness.Manifest{}, fmt.Errorf("manifest must be at ZIP root or one enclosing folder")
	}

	seen := map[string]bool{}
	total := int64(0)
	for _, f := range z.File {
		if macMetadata(f.Name) {
			continue
		}

		// 路径白名单：拒绝反斜杠、NUL、绝对路径、盘符冒号以及非规范路径（含 . / ..）。
		name := strings.TrimSuffix(f.Name, "/")
		if name == "" || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") || strings.Contains(name, ":") || path.Clean(name) != name {
			return harness.Manifest{}, fmt.Errorf("unsafe ZIP path: %q", f.Name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == ".." || part == "." {
				return harness.Manifest{}, fmt.Errorf("unsafe ZIP path")
			}
		}
		if seen[name] {
			return harness.Manifest{}, fmt.Errorf("duplicate ZIP path")
		}
		seen[name] = true

		// 只接受普通文件和目录：符号链接会在解压后指向目标目录以外。
		if f.Mode()&os.ModeSymlink != 0 || (!f.FileInfo().IsDir() && !f.Mode().IsRegular()) {
			return harness.Manifest{}, fmt.Errorf("symlink/special ZIP entry not allowed")
		}

		// 若 ZIP 带一层外层目录，则剥掉前缀；其它文件必须都属于这个目录。
		if prefix != "" {
			if name == strings.TrimSuffix(prefix, "/") && f.FileInfo().IsDir() {
				continue
			}
			if !strings.HasPrefix(name, prefix) {
				return harness.Manifest{}, fmt.Errorf("all files must belong to the single plugin folder")
			}
			name = strings.TrimPrefix(name, prefix)
		}
		if name == "" {
			return harness.Manifest{}, fmt.Errorf("empty plugin path")
		}

		target := filepath.Join(dest, filepath.FromSlash(name))
		// 二次确认落点仍在 dest 内：字符串校验之外再让 filepath 判断一次。
		rel, err := filepath.Rel(dest, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return harness.Manifest{}, fmt.Errorf("ZIP path escapes destination")
		}

		if f.FileInfo().IsDir() {
			if err = os.MkdirAll(target, 0700); err != nil {
				return harness.Manifest{}, err
			}
			continue
		}

		// 先按 ZIP 声明的解压后大小判断配额，避免为超限条目创建文件。
		if f.UncompressedSize64 > uint64(maxPluginBytes-total) {
			return harness.Manifest{}, fmt.Errorf("plugin expanded size exceeds 4 MiB")
		}
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return harness.Manifest{}, err
		}

		source, err := f.Open()
		if err != nil {
			return harness.Manifest{}, err
		}
		// 默认 0600，仅当原条目带可执行位时补上 0100。
		mode := os.FileMode(0600)
		if f.Mode().Perm()&0111 != 0 {
			mode |= 0100
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			source.Close()
			return harness.Manifest{}, err
		}

		// 多读 1 字节用于识别“声明大小与实际不符”的 ZIP；总大小在此兜底。
		n, copyErr := io.Copy(out, io.LimitReader(source, maxPluginBytes-total+1))
		closeErr := out.Close()
		source.Close()
		total += n
		if copyErr != nil {
			return harness.Manifest{}, copyErr
		}
		if closeErr != nil {
			return harness.Manifest{}, closeErr
		}
		if total > maxPluginBytes {
			return harness.Manifest{}, fmt.Errorf("plugin expanded size exceeds 4 MiB")
		}
	}

	// 解压完成后按安装时的同一套规则重读 manifest，保证预览阶段就发现坏包。
	return harness.ReadManifest(dest)
}

// previewZIP 处理上传：限制体积、解压到临时目录、登记预览并返回 manifest。
func (s *Server) previewZIP(w http.ResponseWriter, q *http.Request) {
	if !method(w, q, "POST") {
		return
	}

	// 请求体与 multipart 都按 6 MiB 限制，避免先落盘再判断。
	q.Body = http.MaxBytesReader(w, q.Body, maxUploadBytes)
	if err := q.ParseMultipartForm(maxUploadBytes); err != nil {
		apiError(w, 400, "invalid multipart ZIP or upload over 6 MiB")
		return
	}
	if q.MultipartForm != nil {
		defer q.MultipartForm.RemoveAll()
	}

	file, _, err := q.FormFile("file")
	if err != nil {
		apiError(w, 400, "file ZIP field required")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	if err != nil || len(data) > maxUploadBytes {
		apiError(w, 400, "invalid ZIP upload size")
		return
	}

	parent := filepath.Join(s.config.Store.Home, "imports")
	if err = os.MkdirAll(parent, 0700); err != nil {
		apiError(w, 500, err.Error())
		return
	}
	dir, err := os.MkdirTemp(parent, "preview-")
	if err != nil {
		apiError(w, 500, err.Error())
		return
	}

	// keep 只在整个流程成功后才置真；任何失败分支都会清理临时目录。
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(dir)
		}
	}()

	manifest, err := extractZIP(data, dir)
	if err != nil {
		apiError(w, 400, err.Error())
		return
	}

	s.mu.Lock()
	// 登记前先清理过期预览，避免它们长期占用磁盘。
	for id, p := range s.previews {
		if time.Now().After(p.expires) {
			os.RemoveAll(p.dir)
			delete(s.previews, id)
		}
	}
	// 最多四个待安装预览，防止反复上传把磁盘写满。
	if len(s.previews) >= 4 {
		s.mu.Unlock()
		apiError(w, 429, "at most four pending uploads; install or wait for expiry")
		return
	}
	id := randomID()
	s.previews[id] = preview{dir: dir, manifest: manifest, expires: time.Now().Add(10 * time.Minute)}
	s.mu.Unlock()

	keep = true
	reply(w, 200, map[string]any{"id": id, "manifest": manifest})
}

// installPreview 是导入的第二阶段：消费一次性预览并真正安装，成功后默认仍是 disabled。
func (s *Server) installPreview(w http.ResponseWriter, q *http.Request) {
	if !method(w, q, "POST") {
		return
	}
	var a struct {
		ID    string `json:"preview_id"`
		Trust bool   `json:"trust"`
	}
	if !body(w, q, &a) {
		return
	}
	// 插件是可执行本地代码，必须由用户显式确认信任，不能由前端默认带上。
	if !a.Trust {
		apiError(w, 400, "explicit trust of local plugin code required")
		return
	}

	s.mu.Lock()
	p, ok := s.previews[a.ID]
	// 取走即删除：每个预览只能用于一次安装，重复请求会得到 404。
	if ok {
		delete(s.previews, a.ID)
	}
	s.mu.Unlock()
	if !ok {
		apiError(w, 404, "preview unknown or already used")
		return
	}
	defer os.RemoveAll(p.dir)

	// 过期后目录可能已被清理或被复用，必须先判断再读取。
	if time.Now().After(p.expires) {
		apiError(w, 400, "preview expired; upload again")
		return
	}

	// 安装前重读 manifest 并与预览时比较，防止预览目录在等待期间被替换。
	current, err := harness.ReadManifest(p.dir)
	if err != nil || !reflect.DeepEqual(current, p.manifest) {
		apiError(w, 400, "preview manifest changed; upload again")
		return
	}

	id, err := s.config.Store.Install(p.dir)
	if err != nil {
		apiError(w, 400, err.Error())
		return
	}
	reply(w, 201, map[string]any{"id": id, "enabled": false})
}
