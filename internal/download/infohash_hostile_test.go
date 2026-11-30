package download

import (
	"strings"
	"testing"
)

// Hostile .torrent bytes (from any indexer link) answer an error, never a panic: a length
// that would overflow an offset, nesting with no end, and truncations of a good file.
func TestInfoHashFromFileHostile(t *testing.T) {
	good := "d4:infod6:lengthi1e4:name4:heat12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee"
	if _, err := InfoHashFromFile([]byte(good)); err != nil {
		t.Fatalf("a good torrent: %v", err)
	}
	cases := []string{
		"d9223372036854775807:x",
		"d4:info9223372036854775807:x",
		"d4:infol" + "9223372036854775806:" + "e",
		"d4:info" + strings.Repeat("l", 100000) + strings.Repeat("e", 100000) + "e",
		"d4:info" + strings.Repeat("d", 5000),
		"d-1:x",
		"d4:infoi12",
		"d",
		"d:",
		"d99999999999999999999999:x",
	}
	try := func(c string) (err error) {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic on %.40q: %v", c, r)
			}
		}()
		_, err = InfoHashFromFile([]byte(c))
		return err
	}
	for _, c := range cases {
		if try(c) == nil {
			t.Errorf("%.40q read as a torrent", c)
		}
	}
	// Truncations of a good file: an answer or an error, never a panic.
	for i := 0; i < len(good); i++ {
		_ = try(good[:i])
	}
}

// FuzzInfoHashFromFile: whatever the bytes, no panic.
func FuzzInfoHashFromFile(f *testing.F) {
	for _, s := range []string{"d4:infod4:name1:xee", "d9223372036854775807:x", "d4:info" + strings.Repeat("l", 200)} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = InfoHashFromFile(b)
	})
}
