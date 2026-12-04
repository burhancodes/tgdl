package bot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/burhanverse/tgdl/internal/auth"
	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/settings"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
	"github.com/burhanverse/tgdl/internal/upload"
)

func setupDownloadTestApp(t *testing.T) (*App, *mockMirrorTG, *store.Store) {
	t.Helper()
	tempDir := t.TempDir()
	cfg := &config.Config{
		DataDir:       tempDir,
		OwnerID:       100,
		HasOwner:      true,
		AuthorizedIDs: []int64{100},
		MirrorHosts:   "gofile,fileditch,pixeldrain",
		MirrorRetries: 3,
	}
	_ = os.MkdirAll(cfg.DownloadsDir(), 0o755)
	st, err := store.Open(context.Background(), filepath.Join(tempDir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mockTG := &mockMirrorTG{}
	keys := upload.NewKeys(cfg)
	hosts := upload.NewHosts(cfg, keys)
	reg := settings.NewRegistry()
	setStore := settings.NewStore(tempDir, "", false, "", reg)
	setMgr, err := settings.NewManager(cfg, reg, setStore)
	if err != nil {
		t.Fatalf("settings.NewManager: %v", err)
	}

	app := New(Deps{
		Cfg:         cfg,
		Auth:        auth.New(cfg),
		Store:       st,
		Keys:        keys,
		Hosts:       hosts,
		SettingsMgr: setMgr,
	}, mockTG)
	t.Cleanup(app.Stop)
	return app, mockTG, st
}

func TestDownloadCommand_EngineOverride(t *testing.T) {
	ctx := context.Background()

	t.Run("valid_engine_short_and_long", func(t *testing.T) {
		for _, cmd := range []string{
			"/dl -e direct https://example.com/page",
			"/dl --engine=gallery-dl https://example.com/page",
			"/dl --engine cyberdrop-dl https://example.com/page",
			"/dl -e umd -l 5 --no-cache --cookies-file /etc/passwd https://fapello.com/model/",
			"/dl -e aria2 -c 8 --opt dir=/etc https://example.com/file.zip",
		} {
			app, _, st := setupDownloadTestApp(t)
			app.Dispatch(ctx, makeMsgUpdate(cmd, nil, nil, nil))
			jobs, err := st.ActiveJobsForChat(ctx, 100)
			if err != nil || len(jobs) != 1 {
				t.Fatalf("%q: expected 1 job, got %d (err: %v)", cmd, len(jobs), err)
			}
			args := dl.ParseArgs(jobs[0].Args)
			if args.Engine == "" {
				t.Errorf("%q: expected non-empty engine", cmd)
			}
			if strings.Contains(cmd, "umd") {
				wantExtra := []string{"-l", "5", "--no-cache"}
				if len(args.ExtraArgs) != len(wantExtra) || args.ExtraArgs[0] != wantExtra[0] || args.ExtraArgs[1] != wantExtra[1] || args.ExtraArgs[2] != wantExtra[2] {
					t.Errorf("expected umd ExtraArgs %v, got %v", wantExtra, args.ExtraArgs)
				}
			}
			if strings.Contains(cmd, "aria2") {
				if args.AriaOptions["max-connection-per-server"] != "8" {
					t.Errorf("expected aria2 max-connection-per-server=8, got %+v", args.AriaOptions)
				}
				if _, blocked := args.AriaOptions["dir"]; blocked {
					t.Errorf("blocked aria2 option dir should be stripped")
				}
			}
		}
	})

	t.Run("invalid_engine_rejected", func(t *testing.T) {
		app, mockTG, st := setupDownloadTestApp(t)
		app.Dispatch(ctx, makeMsgUpdate("/dl -e unknown https://example.com/file.zip", nil, nil, nil))
		jobs, _ := st.ActiveJobsForChat(ctx, 100)
		if len(jobs) != 0 {
			t.Fatalf("expected 0 jobs for invalid engine, got %d", len(jobs))
		}
		if len(mockTG.sends) == 0 || !strings.Contains(mockTG.sends[0], "Invalid engine") {
			t.Errorf("expected invalid engine reply, got %v", mockTG.sends)
		}
	})
}

func TestDownloadCommand_PresetRejectsTo(t *testing.T) {
	ctx := context.Background()
	for _, cmd := range []string{
		"/gofile -to pd https://example.com/file.mp4",
		"/pd -to gofile https://example.com/file.mp4",
		"/fd --to=pd https://example.com/file.mp4",
	} {
		app, mockTG, st := setupDownloadTestApp(t)
		app.Dispatch(ctx, makeMsgUpdate(cmd, nil, nil, nil))
		jobs, _ := st.ActiveJobsForChat(ctx, 100)
		if len(jobs) != 0 {
			t.Fatalf("%q: expected 0 jobs, got %d", cmd, len(jobs))
		}
		if len(mockTG.sends) == 0 || !strings.Contains(mockTG.sends[0], "-to cannot be used") {
			t.Errorf("%q: expected -to rejection, got %v", cmd, mockTG.sends)
		}
	}
}

func TestDownloadCommand_GofileBranch(t *testing.T) {
	ctx := context.Background()

	t.Run("gofile_url_downloads_without_prefix", func(t *testing.T) {
		app, _, st := setupDownloadTestApp(t)
		app.Dispatch(ctx, makeMsgUpdate("/gofile https://gofile.io/d/abc123", nil, nil, nil))
		jobs, _ := st.ActiveJobsForChat(ctx, 100)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 job, got %d", len(jobs))
		}
		if jobs[0].URL != "https://gofile.io/d/abc123" {
			t.Errorf("expected plain URL, got %q", jobs[0].URL)
		}
		args := dl.ParseArgs(jobs[0].Args)
		if args.IsMirror {
			t.Errorf("expected IsMirror=false for gofile link")
		}
	})

	t.Run("non_gofile_url_mirrors_to_gofile", func(t *testing.T) {
		app, _, st := setupDownloadTestApp(t)
		app.Dispatch(ctx, makeMsgUpdate("/gofile https://example.com/video.mp4", nil, nil, nil))
		jobs, _ := st.ActiveJobsForChat(ctx, 100)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 job, got %d", len(jobs))
		}
		if jobs[0].URL != "https://example.com/video.mp4" {
			t.Errorf("expected plain URL, got %q", jobs[0].URL)
		}
		args := dl.ParseArgs(jobs[0].Args)
		if !args.IsMirror || len(args.MirrorHosts) != 1 || args.MirrorHosts[0] != "gofile" {
			t.Errorf("expected mirror to gofile, got %+v", args)
		}
	})
}

func TestDownloadCommand_SmartGetRouting(t *testing.T) {
	ctx := context.Background()

	t.Run("get_setting_key", func(t *testing.T) {
		app, mockTG, st := setupDownloadTestApp(t)
		u := makeMsgUpdate("/get LOG_LEVEL", nil, nil, nil)
		u.Message.Chat.Type = "private"
		app.Dispatch(ctx, u)
		jobs, _ := st.ActiveJobsForChat(ctx, 100)
		if len(jobs) != 0 {
			t.Fatalf("expected 0 jobs for /get LOG_LEVEL, got %d", len(jobs))
		}
		if len(mockTG.sends) == 0 || !strings.Contains(mockTG.sends[0], "LOG_LEVEL") {
			t.Errorf("expected settings card for LOG_LEVEL, got %v", mockTG.sends)
		}
	})

	t.Run("get_url_downloads", func(t *testing.T) {
		app, _, st := setupDownloadTestApp(t)
		app.Dispatch(ctx, makeMsgUpdate("/get https://example.com/file.mp4", nil, nil, nil))
		jobs, _ := st.ActiveJobsForChat(ctx, 100)
		if len(jobs) != 1 || jobs[0].URL != "https://example.com/file.mp4" {
			t.Fatalf("expected 1 download job, got %+v", jobs)
		}
	})

	t.Run("get_reply_media_unzip", func(t *testing.T) {
		app, _, st := setupDownloadTestApp(t)
		rep := &Message{ID: 5, Document: &Document{FileID: "doc1", FileName: "pack.zip", FileSize: 100}}
		app.Dispatch(ctx, makeMsgUpdate("/get -uz", rep, nil, nil))
		jobs, _ := st.ActiveJobsForChat(ctx, 100)
		if len(jobs) != 1 || jobs[0].URL != "unzip:pack.zip" {
			t.Fatalf("expected unzip job, got %+v", jobs)
		}
	})
}

func TestDownloadCommand_AliasesAndReplies(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		text       string
		wantURL    string
		wantEngine string
		wantUnzip  bool
		wantMirror bool
	}{
		{"/d https://example.com/a.mp4", "https://example.com/a.mp4", "", false, false},
		{"/direct https://example.com/a", "https://example.com/a", "direct", false, false},
		{"/gdl https://pixiv.net/artworks/1", "https://pixiv.net/artworks/1", "gallery-dl", false, false},
		{"/cdl https://cyberdrop.me/a/1", "https://cyberdrop.me/a/1", "cyberdrop-dl", false, false},
		{"/tor magnet:?xt=urn:btih:abc", "magnet:?xt=urn:btih:abc", "aria2", false, false},
		{"/aria -s 4 https://example.com/a.iso", "https://example.com/a.iso", "aria2", false, false},
		{"/mega https://mega.nz/file/123#k", "https://mega.nz/file/123#k", "", false, false},
		{"/gd2tg https://drive.google.com/file/d/123/view", "https://drive.google.com/file/d/123/view", "", false, false},
		{"/gfdl QGjyK2", "QGjyK2", "", false, false},
		{"/unzip https://example.com/a.zip", "https://example.com/a.zip", "", true, false},
		{"/m https://example.com/a.mp4", "https://example.com/a.mp4", "", false, true},
	}

	for _, tc := range cases {
		app, _, st := setupDownloadTestApp(t)
		app.Dispatch(ctx, makeMsgUpdate(tc.text, nil, nil, nil))
		jobs, err := st.ActiveJobsForChat(ctx, 100)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%q: expected 1 job, got %d (err: %v)", tc.text, len(jobs), err)
		}
		if jobs[0].URL != tc.wantURL {
			t.Errorf("%q: URL = %q, want %q", tc.text, jobs[0].URL, tc.wantURL)
		}
		args := dl.ParseArgs(jobs[0].Args)
		if args.Engine != tc.wantEngine || args.Unzip != tc.wantUnzip || args.IsMirror != tc.wantMirror {
			t.Errorf("%q: args = %+v", tc.text, args)
		}
	}

	t.Run("replied_torrent_and_metalink", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			prefix string
		}{
			{"linux.torrent", "torrent:"},
			{"files.metalink", "metalink:"},
		} {
			app, _, st := setupDownloadTestApp(t)
			rep := &Message{ID: 7, Document: &Document{FileID: "f1", FileName: tc.name, FileSize: 10}}
			app.Dispatch(ctx, makeMsgUpdate("/dl -s 4", rep, nil, nil))
			jobs, _ := st.ActiveJobsForChat(ctx, 100)
			if len(jobs) != 1 || !strings.HasPrefix(jobs[0].URL, tc.prefix) {
				t.Fatalf("%s: expected job URL with prefix %q, got %+v", tc.name, tc.prefix, jobs)
			}
			args := dl.ParseArgs(jobs[0].Args)
			if args.AriaOptions["split"] != "4" {
				t.Errorf("%s: expected aria split=4, got %+v", tc.name, args.AriaOptions)
			}
		}
	})
}

var _ = tg.SendOpts{}
