package internal_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoComments(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := wd
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			t.Fatal("could not find repo root")
		}
		root = parent
	}

	touchedFiles := []string{
		"cmd/gensettings/main.go",
		"cmd/loadtest/main.go",
		"cmd/nametest/main.go",
		"cmd/tgdl/main.go",
		"internal/archive/extract.go",
		"internal/auth/auth.go",
		"internal/auth/auth_test.go",
		"internal/bot/app.go",
		"internal/bot/bot_test.go",
		"internal/bot/cmd_download.go",
		"internal/bot/cmd_misc.go",
		"internal/bot/cmd_rename.go",
		"internal/bot/download_test.go",
		"internal/bot/help.go",
		"internal/bot/mirror_test.go",
		"internal/bot/rename_session.go",
		"internal/bot/rename_session_test.go",
		"internal/bot/settings.go",
		"internal/bot/settings_test.go",
		"internal/bot/types.go",
		"internal/config/config.go",
		"internal/config/config_test.go",
		"internal/diskgov/decide.go",
		"internal/diskgov/diskgov_test.go",
		"internal/diskgov/governor.go",
		"internal/diskgov/policy.go",
		"internal/dl/direct.go",
		"internal/dl/dl_test.go",
		"internal/dl/gofile.go",
		"internal/dl/gofile_test.go",
		"internal/dl/hls.go",
		"internal/dl/procgate.go",
		"internal/dl/procgate_test.go",
		"internal/dl/subproc.go",
		"internal/dl/types.go",
		"internal/dl/umd.go",
		"internal/dl/umd_test.go",
		"internal/fsutil/disk.go",
		"internal/fsutil/disk_test.go",
		"internal/fsutil/fsutil.go",
		"internal/fsutil/fsutil_test.go",
		"internal/gdrive/gdrive.go",
		"internal/jobs/diskgov_integration_test.go",
		"internal/jobs/manager.go",
		"internal/jobs/manager_test.go",
		"internal/jobs/ordering.go",
		"internal/jobs/ordering_test.go",
		"internal/jobs/pipeline.go",
		"internal/jobs/pipeline_archive_test.go",
		"internal/jobs/pipeline_mirror_test.go",
		"internal/jobs/pipeline_retry_test.go",
		"internal/jobs/rename_test.go",
		"internal/jobs/semaphore.go",
		"internal/jobs/semaphore_test.go",
		"internal/jobs/smart.go",
		"internal/jobs/smart_test.go",
		"internal/jobs/sources.go",
		"internal/jobs/state.go",
		"internal/jobs/tgupload.go",
		"internal/jobs/tgupload_test.go",
		"internal/jobs/umd_test.go",
		"internal/logging/logging.go",
		"internal/media/media.go",
		"internal/mega/mega.go",
		"internal/memguard_test.go",
		"internal/nocomments_test.go",
		"internal/pacing/pacing.go",
		"internal/pacing/pacing_test.go",
		"internal/rename/rename.go",
		"internal/rename/rename_test.go",
		"internal/status/card.go",
		"internal/status/format.go",
		"internal/status/status_test.go",
		"internal/status/system.go",
		"internal/store/store.go",
		"internal/store/store_test.go",
		"internal/tg/mtproto.go",
		"internal/tg/mtproto_test.go",
		"internal/tg/rpcguard.go",
		"internal/tg/rpcguard_test.go",
		"internal/tg/tg.go",
		"internal/torrent/aria2.go",
		"internal/torrent/aria2_test.go",
		"internal/torrent/bencode.go",
		"internal/torrent/magnetio.go",
		"internal/torrent/magnetio_test.go",
		"internal/torrent/trackers.go",
		"internal/upload/fileditch.go",
		"internal/upload/fileditch_test.go",
		"internal/upload/gofile.go",
		"internal/upload/hosts.go",
		"internal/upload/hosts_test.go",
		"internal/upload/keys.go",
		"internal/upload/pixeldrain.go",
	}

	settingsDir := filepath.Join(root, "internal", "settings")
	entries, err := os.ReadDir(settingsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".go") {
			touchedFiles = append(touchedFiles, filepath.Join("internal", "settings", e.Name()))
		}
	}

	allowedPrefixes := []string{
		"//go:build",
		"//go:embed",
		"//go:generate",
		"//go:linkname",
		"//nolint",
		"// Code generated",
	}

	fset := token.NewFileSet()
	var violations []string

	for _, rel := range touchedFiles {
		fullPath := filepath.Join(root, rel)
		node, err := parser.ParseFile(fset, fullPath, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}

		for _, cg := range node.Comments {
			for _, c := range cg.List {
				text := strings.TrimSpace(c.Text)
				isAllowed := false
				for _, prefix := range allowedPrefixes {
					if strings.HasPrefix(text, prefix) {
						isAllowed = true
						break
					}
				}
				if !isAllowed {
					pos := fset.Position(c.Pos())
					violations = append(violations, rel+":"+pos.String()+": "+text)
				}
			}
		}
	}

	if len(violations) > 0 {
		t.Errorf("found %d comments in touched files violating zero-comment policy:\n%s", len(violations), strings.Join(violations, "\n"))
	}
}
