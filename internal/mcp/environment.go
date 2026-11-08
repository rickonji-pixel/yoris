package mcpclient

import (
	"os"
)

// ProcessEnv 构造插件的最小环境：禁用字节码与缓冲，只透传路径和区域设置等必要变量。
func ProcessEnv() []string {
	out := []string{"PYTHONDONTWRITEBYTECODE=1", "PYTHONUTF8=1"}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TMPDIR"} {
		if v, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+v)
		}
	}
	return out
}
