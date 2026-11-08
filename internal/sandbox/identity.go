package sandbox

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
)

var taskIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func signature(v any) string { b, _ := json.Marshal(v); return fmt.Sprintf("%x", sha256.Sum256(b)) }
