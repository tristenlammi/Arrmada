//go:build !linux

package debridpath

import "testing"

// forceFallback: off Linux the fallbacks are all there is.
func forceFallback(*testing.T) {}
