//go:build !linux

package debridpath

import "time"

func lchtimes(string, time.Time) error { return nil }
