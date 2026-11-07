package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DecodeStrict preserves numbers until validation and rejects ambiguous objects.
// Scalar values are also allowed: the CLI uses this for individual config fields.
// 严格解码分三层：先确认整段输入只有一个 JSON 值；再扫描 token 拒绝重复 key 与过深嵌套；
// 最后用 DisallowUnknownFields 真正解码到目标结构体。重复 key 必须提前拦，
// 因为 encoding/json 默认会静默让后一个值覆盖前一个。
func DecodeStrict(data []byte, dst any) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("JSON must be valid UTF-8")
	}

	// 第一次扫描只做结构检查，不写入 dst，失败时不会留下部分解码结果。
	scan := json.NewDecoder(bytes.NewReader(data))
	scan.UseNumber()
	if err := checkJSONValue(scan, 0); err != nil {
		return err
	}
	if _, err := scan.Token(); err != io.EOF {
		return fmt.Errorf("expected exactly one JSON value")
	}

	// 第二次才真正解码；UseNumber 保住原始数字文本，避免大整数被 float64 提前截断。
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	d.DisallowUnknownFields()
	return d.Decode(dst)
}

// checkJSONValue 递归扫描一个 JSON 值：限制嵌套深度、拒绝重复字段，并保证分隔符配对。
func checkJSONValue(d *json.Decoder, depth int) error {
	if depth > 128 {
		return fmt.Errorf("JSON nesting exceeds 128 levels")
	}

	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, container := token.(json.Delim)
	if !container {
		return nil
	}

	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			token, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := token.(string)
			if !ok {
				return fmt.Errorf("expected object key")
			}
			// 重复 key 会让“看到的”和“实际生效的”不一致，直接判为非法。
			if seen[key] {
				return fmt.Errorf("duplicate JSON field %q", key)
			}
			seen[key] = true
			if err := checkJSONValue(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := checkJSONValue(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter")
	}
	_, err = d.Token()
	return err
}

// Bound the decimal representation/exponent before big.Rat to avoid allocations
// proportional to attacker-controlled exponents. The supported schema is finite
// numbers with <=128 characters and decimal exponents in [-308,308].
// 先做长度与指数范围限制，再构造 big.Rat，避免攻击者用巨大指数放大内存分配。
func numericValue(v any) (*big.Rat, bool) {
	var raw string
	switch n := v.(type) {
	case json.Number:
		raw = string(n)
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, false
		}
		raw = strconv.FormatFloat(n, 'g', -1, 64)
	default:
		return nil, false
	}

	if len(raw) == 0 || len(raw) > 128 || !json.Valid([]byte(raw)) {
		return nil, false
	}
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		e, err := strconv.Atoi(raw[i+1:])
		if err != nil || e < -308 || e > 308 {
			return nil, false
		}
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(raw)
	return r, ok
}

// sameValue 比较两个 JSON 值：数值按数学值比较（1 与 1.0 相等），字符串/布尔严格比较。
func sameValue(a, b any) bool {
	// 只要一侧能解析为数字，就走精确有理数比较，避免浮点误差影响 enum 判定。
	if x, ok := numericValue(a); ok {
		y, ok := numericValue(b)
		return ok && x.Cmp(y) == 0
	}

	switch x := a.(type) {
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	}
	return false
}
