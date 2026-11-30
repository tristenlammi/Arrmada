package torbox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// The live test calls the real TorBox API. It only runs when ARRMADA_TORBOX_LIVE=1 and
// TORBOX_API_KEY are set; CI never sets them. It adds and deletes nothing: user/me, one
// cache check (Big Buck Bunny, Blender's public torrent) and the account list.
//
//	ARRMADA_TORBOX_LIVE=1 TORBOX_API_KEY=… go test -run Live -v ./internal/debrid/torbox
const bigBuckBunnyHash = "dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c"

// userMeSafe are the user/me fields whose values may be printed. Everything else (email,
// ids, tokens, settings) is printed by name only.
var userMeSafe = map[string]bool{
	"plan": true, "additional_concurrent_slots": true, "is_subscribed": true, "premium_expires_at": true,
	"cooldown_until": true, "total_downloaded": true, "server": true, "is_vendor": true,
	"long_term_storage": true, "long_term_seeding": true, "created_at": true, "updated_at": true,
}

func liveClient(t *testing.T) (*Client, string) {
	if os.Getenv("ARRMADA_TORBOX_LIVE") != "1" {
		t.Skip("live TorBox test: set ARRMADA_TORBOX_LIVE=1 and TORBOX_API_KEY")
	}
	key := strings.TrimSpace(os.Getenv("TORBOX_API_KEY"))
	if key == "" {
		t.Skip("TORBOX_API_KEY is not set")
	}
	return NewWithKey(key), key
}

func TestLiveUserMeFields(t *testing.T) {
	_, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, DefaultBaseURL+"/v1/api/user/me", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(redactString(err.Error(), key))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var env struct {
		Success bool                       `json:"success"`
		Data    map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("user/me answered %d with no JSON", resp.StatusCode)
	}
	names := make([]string, 0, len(env.Data))
	for k := range env.Data {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if userMeSafe[k] {
			t.Logf("user/me %s = %s", k, redactString(string(env.Data[k]), key))
		} else {
			t.Logf("user/me %s (value not printed)", k)
		}
	}
}

func TestLiveAccountCacheList(t *testing.T) {
	c, key := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a, err := c.Account(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("account: plan %d (%s), paid %v, slots %d, permanent %d GB", a.Plan, a.PlanName, a.Paid, a.Slots, a.PermanentBytes>>30)

	items, err := c.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("mylist: %d items", len(items))
	hashes := []string{bigBuckBunnyHash, strings.Repeat("0", 40)}
	for _, it := range items {
		t.Logf("  item %s %q hash=%s state=%s files=%d", it.ID, it.Name, it.Hash, it.State, len(it.Files))
		hashes = append(hashes, it.Hash)
		for _, f := range it.Files {
			if strings.Contains(f.Name, key) {
				t.Fatal("a file name carries the key")
			}
			t.Logf("    file %s %q %d", f.ID, f.Name, f.Size)
		}
	}

	start := time.Now()
	cached, err := c.CheckCached(ctx, hashes)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("checkcached of %d hashes took %v; %d cached", len(hashes), time.Since(start), len(cached))
	if _, ok := cached[strings.Repeat("0", 40)]; ok {
		t.Error("an all-zero hash reads as cached")
	}
	if len(cached) == 0 {
		t.Fatal("nothing cached, not even the account's own items")
	}
	for h, cd := range cached {
		t.Logf("cached %s: %q, %d bytes, %d files listed", h, cd.Name, cd.Size, len(cd.Files))
		for _, f := range cd.Files {
			t.Logf("  file %q %d", f.Name, f.Size)
		}
	}
}
