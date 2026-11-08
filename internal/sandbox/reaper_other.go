//go:build !linux

package sandbox

import "fmt"

func enableSubreaper() error { return fmt.Errorf("sandbox command workers require Linux") }
func reapDescendants() error { return fmt.Errorf("sandbox command workers require Linux") }
