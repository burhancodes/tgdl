package dl

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/upload"
)

func TestIsUMDURL(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://bunkr.cr/a/abc123", true},
		{"https://cdn.bunkr.si/v/xyz", true},
		{"https://coomer.st/onlyfans/user/foo", true},
		{"https://cyberdrop.me/a/123", true},
		{"https://erome.com/a/abc", true},
		{"https://www.erome.com/a/abc", true},
		{"https://fapello.com/model/", true},
		{"https://imaglr.com/post/123", true},
		{"https://jpg6.su/img/abc", true},
		{"https://kemono.cr/patreon/user/123", true},
		{"https://www.reddit.com/r/pics/comments/1k33i8/x/", true},
		{"https://old.reddit.com/r/pics/", true},
		{"https://redgifs.com/watch/abc", true},
		{"https://saint2.su/embed/abc", true},
		{"https://simpcity.cr/threads/abc.123/", true},
		{"HTTPS://FAPELLO.COM/Model/", true},
		{"http://fapello.com/model/", true},

		{"https://notbunkr.cr/a/123", false},
		{"https://bunkr.cr.evil.com/a/123", false},
		{"https://myerome.com/a/123", false},
		{"https://fakecoomer.st/user/1", false},
		{"ftp://fapello.com/file.jpg", false},
		{"javascript:alert(1)", false},
		{"not a url", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := IsUMDURL(tc.url); got != tc.want {
			t.Errorf("IsUMDURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}

	if !IsUMDPrimaryHost("https://fapello.com/model/") {
		t.Errorf("expected fapello.com to be primary UMD host")
	}
	if !IsUMDPrimaryHost("https://simpcity.cr/threads/1/") {
		t.Errorf("expected simpcity.cr to be primary UMD host")
	}
	if IsUMDPrimaryHost("https://bunkr.cr/a/123") {
		t.Errorf("expected bunkr.cr to be overlap host, not primary")
	}
	if IsUMDPrimaryHost("https://www.reddit.com/r/pics/") {
		t.Errorf("expected reddit.com to be overlap host, not primary")
	}
}

func TestBuildUMDArgsAndSanitize(t *testing.T) {
	extra := []string{
		"-l", "15",
		"--parallel=4",
		"-e", "jpg,MP4",
		"--no-cache",
		"-d", "/etc/evil",
		"--dir=/tmp/evil",
		"--cookies-file", "/etc/passwd",
		"--cf=/etc/shadow",
		"--cookies-auto",
		"--ca",
		"--exec", "sh",
		"-l", "0",
		"-p", "99",
		"-e", "../bad",
		"--unknown",
		"positional",
	}

	args := buildUMDArgs("https://fapello.com/model/", "/data/dest", "/auth/1/cookies.txt", extra)
	want := []string{
		"--no-telemetry",
		"--cookies-file", "/auth/1/cookies.txt",
		"-l", "15",
		"-p", "4",
		"-e", "jpg,mp4",
		"--no-cache",
		"-d", "/data/dest",
		"https://fapello.com/model/",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("buildUMDArgs =\n%v\nwant:\n%v", args, want)
	}
	if args[len(args)-1] != "https://fapello.com/model/" {
		t.Fatalf("URL must be last arg, got %q", args[len(args)-1])
	}
}

func writeFakeUMDScript(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "umd-dl")
	script := `#!/usr/bin/env bash
set -euo pipefail
dest=""
url=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--dir) dest="$2"; shift 2 ;;
    --cookies-file|--cf|-l|--limit|-p|--parallel|-e|--extensions) shift 2 ;;
    --no-telemetry|--no-cache) shift ;;
    *) url="$1"; shift ;;
  esac
done
sub="${dest}/Fapello/testmodel"
mkdir -p "${sub}"
printf 'cache' > "${sub}/_cache.gob"
printf '# UMD - Download Report\n' > "${sub}/_report.md"

case "${UMD_TEST_MODE:-success}" in
  success)
    printf 'img1' > "${sub}/001.jpg"
    printf 'img2' > "${sub}/002.jpg"
    printf 'Downloading   [2/2]  100.0%%\n'
    exit 0
    ;;
  partial)
    printf 'img1' > "${sub}/001.jpg"
    printf 'Downloading   [1/2]  50.0%%\n'
    printf 'warning: item 2 failed\n' >&2
    exit 0
    ;;
  total_fail)
    printf '🧨 no extractor found for URL: %s\n' "${url}"
    exit 0
    ;;
  sleep_cancel)
    sleep 30 &
    child=$!
    printf '%s' "${child}" > "${UMD_CHILD_PID_FILE}"
    wait "${child}"
    exit 0
    ;;
  large_output)
    printf 'img1' > "${sub}/001.jpg"
    python3 -c 'import sys; sys.stdout.write("A"*300000+"\n"); sys.stderr.write("B"*300000+"\n")'
    exit 0
    ;;
esac
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunUMD_FakeBinary(t *testing.T) {
	binDir := t.TempDir()
	binPath := writeFakeUMDScript(t, binDir)
	dataDir := t.TempDir()
	cfg := &config.Config{
		DataDir:    dataDir,
		UMDEnabled: true,
		UMDBinary:  binPath,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)
	runner := NewRunner(cfg, upload.NewKeys(cfg))

	t.Run("success", func(t *testing.T) {
		t.Setenv("UMD_TEST_MODE", "success")
		dest := t.TempDir()
		var progressSeen int
		res, err := runner.Run(context.Background(), "https://fapello.com/testmodel/", dest, RunOpts{
			Chain:      []Engine{EngineUMD},
			OnProgress: func(n int, _, _ string) { progressSeen = n },
		})
		if err != nil || !res.OK {
			t.Fatalf("expected OK, got res=%+v err=%v", res, err)
		}
		if len(res.Files) != 2 {
			t.Fatalf("expected 2 media files, got %v", res.Files)
		}
		if progressSeen != 2 {
			t.Errorf("expected progress count 2, got %d", progressSeen)
		}
	})

	t.Run("partial_failure", func(t *testing.T) {
		t.Setenv("UMD_TEST_MODE", "partial")
		dest := t.TempDir()
		res, err := runner.Run(context.Background(), "https://fapello.com/testmodel/", dest, RunOpts{
			Chain: []Engine{EngineUMD},
		})
		if err != nil || !res.OK || len(res.Files) != 1 {
			t.Fatalf("expected partial success with 1 file, got res=%+v err=%v", res, err)
		}
	})

	t.Run("total_failure", func(t *testing.T) {
		t.Setenv("UMD_TEST_MODE", "total_fail")
		dest := t.TempDir()
		res, err := runner.Run(context.Background(), "http://127.0.0.1:1/testmodel/", dest, RunOpts{
			Chain: []Engine{EngineUMD},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.OK {
			t.Fatalf("expected OK=false on total failure, got %+v", res)
		}
		if !strings.Contains(res.ErrorTail, "no extractor found") {
			t.Errorf("expected error tail to contain UMD error, got %q", res.ErrorTail)
		}
	})

	t.Run("cancel_kills_process_and_cleans_temp", func(t *testing.T) {
		t.Setenv("UMD_TEST_MODE", "sleep_cancel")
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		t.Setenv("UMD_CHILD_PID_FILE", pidFile)
		dest := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())

		go func() {
			for i := 0; i < 40; i++ {
				if b, err := os.ReadFile(pidFile); err == nil && len(b) > 0 {
					cancel()
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			cancel()
		}()

		_, err := runner.Run(ctx, "https://fapello.com/testmodel/", dest, RunOpts{
			Chain: []Engine{EngineUMD},
		})
		if err == nil {
			t.Fatalf("expected context cancel error")
		}
		if b, rerr := os.ReadFile(pidFile); rerr == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				time.Sleep(100 * time.Millisecond)
				if proc, ferr := os.FindProcess(pid); ferr == nil {
					_ = proc.Kill()
				}
			}
		}
		entries, _ := os.ReadDir(cfg.DownloadsDir())
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "job_umd_tmp_") {
				t.Errorf("expected temp dir %s to be cleaned up", e.Name())
			}
		}
	})

	t.Run("large_output_bounded_no_deadlock", func(t *testing.T) {
		t.Setenv("UMD_TEST_MODE", "large_output")
		dest := t.TempDir()
		ok, errTail, _, err := runner.runUMD(context.Background(), "https://fapello.com/testmodel/", dest, RunOpts{}, 0, map[string]struct{}{})
		if err != nil || !ok {
			t.Fatalf("expected large_output to succeed, ok=%v err=%v tail=%q", ok, err, errTail)
		}
		if len(errTail) > 3000 {
			t.Fatalf("expected bounded error tail <= 3000, got %d", len(errTail))
		}
	})
}
