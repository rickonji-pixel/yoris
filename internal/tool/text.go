package tool

import (
	"strings"
)

// Preview 按 rune 截断错误摘要，避免把多字节字符切成非法 UTF-8。
func Preview(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}
