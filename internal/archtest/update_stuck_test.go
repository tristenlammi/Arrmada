package archtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// fakeDocker stands in for docker in update.sh's stuck-container helpers. Every call is
// logged. `compose up` fails the first time as FAKE_UP says ("stuck": the 2026-12-14
// error; "other": a plain failure) and works after; `rm -f` works when FAKE_RM=ok, and
// `container inspect` finds the container until it was removed.
const fakeDocker = `#!/bin/sh
echo "$*" >> "$FAKE_DIR/calls"
case "$1 $2" in
"compose up")
  if [ ! -f "$FAKE_DIR/upped" ]; then
    touch "$FAKE_DIR/upped"
    case "$FAKE_UP" in
    stuck) echo 'Error response from daemon: cannot stop container: 3f2a: tried to kill container, but did not receive an exit event' >&2; exit 1 ;;
    conflict) echo 'Error response from daemon: Conflict. The container name "/Arrmada-app" is already in use by container "3f2a". You have to remove (or rename) that container to be able to reuse that name.' >&2; exit 1 ;;
    other) echo 'failed to solve: process "/bin/sh -c go build" did not complete successfully' >&2; exit 17 ;;
    esac
  fi
  exit 0 ;;
"rm -f")
  if [ "$FAKE_RM" = ok ]; then touch "$FAKE_DIR/removed"; exit 0; fi
  echo 'Error response from daemon: cannot remove container: did not receive an exit event' >&2; exit 1 ;;
"container inspect")
  [ -f "$FAKE_DIR/removed" ] && exit 1
  exit 0 ;;
esac
exit 0
`

// stuckBlock is update.sh's stuck-container helpers, between their markers.
func stuckBlock(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "update.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	start := strings.Index(s, "# ── stuck container ──")
	end := strings.Index(s, "# ── end stuck container ──")
	if start < 0 || end < start {
		t.Fatal("update.sh has no stuck container block")
	}
	return s[start:end]
}

// update.sh's compose_up_app, against a fake docker: a container that won't stop (or still
// holds the name) is removed once and the start retried; one that can't be removed stops
// the script with the mount instructions (no rollback attempted); any other failure is
// returned as compose's own; a clean start is one call.
func TestUpdateRecoversFromAStuckContainer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX sh")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	block := stuckBlock(t)
	for _, tc := range []struct {
		name, up, rm string
		wantRC       string
		wantCalls    []string
		wantOut      []string
	}{
		{"clean start", "", "ok", "rc=0", []string{"compose up -d --no-build --no-deps arrmada-app"}, nil},
		{"stuck, removed", "stuck", "ok", "rc=0", []string{
			"compose up -d --no-build --no-deps arrmada-app", "rm -f Arrmada-app", "container inspect Arrmada-app",
			"compose up -d --no-build --no-deps arrmada-app"}, []string{"Removing it"}},
		{"name conflict, removed", "conflict", "ok", "rc=0", []string{
			"compose up -d --no-build --no-deps arrmada-app", "rm -f Arrmada-app", "container inspect Arrmada-app",
			"compose up -d --no-build --no-deps arrmada-app"}, nil},
		{"stuck for good", "stuck", "fail", "exit=1", []string{
			"compose up -d --no-build --no-deps arrmada-app", "rm -f Arrmada-app", "container inspect Arrmada-app"},
			[]string{"ps -eo pid,stat,cmd | awk '$2 ~ /^D/'", "debrid-unmount", "debrid-mount", "docker rm -f Arrmada-app", "instead of trying to go back"}},
		{"another failure", "other", "ok", "rc=17", []string{"compose up -d --no-build --no-deps arrmada-app"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o755); err != nil {
				t.Fatal(err)
			}
			script := "set -eu\nsay() { printf '%s\\n' \"$*\"; }\n" + block +
				"if compose_up_app --no-build --no-deps; then echo rc=0; else echo rc=$?; fi\n"
			cmd := exec.Command("sh", "-c", script, "update-test")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_DIR="+dir, "FAKE_UP="+tc.up, "FAKE_RM="+tc.rm)
			out, err := cmd.CombinedOutput()
			got := string(out)
			rc := ""
			if i := strings.LastIndex(got, "rc="); i >= 0 {
				rc = strings.TrimSpace(got[i:])
			} else if ee, ok := err.(*exec.ExitError); ok {
				rc = "exit=" + strconv.Itoa(ee.ExitCode())
			}
			if rc != tc.wantRC {
				t.Fatalf("result %q, want %q; output:\n%s", rc, tc.wantRC, got)
			}
			b, _ := os.ReadFile(filepath.Join(dir, "calls"))
			calls := strings.Split(strings.TrimSpace(string(b)), "\n")
			if strings.Join(calls, "|") != strings.Join(tc.wantCalls, "|") {
				t.Fatalf("docker calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(tc.wantCalls, "\n"))
			}
			for _, w := range tc.wantOut {
				if !strings.Contains(got, w) {
					t.Errorf("output lacks %q:\n%s", w, got)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(dir, ".arrmada-up.*")); len(left) != 0 {
				t.Errorf("temp files left behind: %v", left)
			}
		})
	}
}
