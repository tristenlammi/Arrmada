//go:build !linux

package debridpath

import "io/fs"

// Off Linux (development builds; the debrid mounts need Linux) only the fallbacks exist.

func exchange(a, b string) error { return exchangeFallback(a, b) }

func renameNoReplace(a, b string) error { return noReplaceFallback(a, b) }

// ForceFallbackForTest does nothing off Linux: the fallbacks are all there is. Tests only.
func ForceFallbackForTest() (restore func()) { return func() {} }

// LinkCount is how many names a file has; off Linux it can't tell and says 1.
func LinkCount(fs.FileInfo) uint64 { return 1 }
