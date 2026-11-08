package tool

import (
	"crypto/rand"
	"encoding/hex"
)

func NewID() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
