//go:build !linux

package debridpath

// Off Linux (development builds; the debrid mounts need Linux) only the fallbacks exist.

func exchange(a, b string) error { return exchangeFallback(a, b) }

func renameNoReplace(a, b string) error { return noReplaceFallback(a, b) }
