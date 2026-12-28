package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/burhanverse/tgdl/internal/auth"
	"github.com/burhanverse/tgdl/internal/bot"
	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/jobs"
	"github.com/burhanverse/tgdl/internal/logging"
	"github.com/burhanverse/tgdl/internal/pacing"
	"github.com/burhanverse/tgdl/internal/settings"
	"github.com/burhanverse/tgdl/internal/store"
	"github.com/burhanverse/tgdl/internal/tg"
	"github.com/burhanverse/tgdl/internal/torrent"
	"github.com/burhanverse/tgdl/internal/upload"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	closeLog := logging.Setup(cfg)
	defer closeLog()
	if err := cfg.Validate(); err != nil {
		return err
	}

	initMemoryLimit(cfg)
	if os.Getenv("TGDL_PPROF") == "1" {
		go func() {
			slog.Info("starting pprof on 127.0.0.1:6060")
			if err := http.ListenAndServe("127.0.0.1:6060", nil); err != nil {
				slog.Warn("pprof server error", "err", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logging.StartLogTruncator(ctx, cfg.LogDir, 10<<20, "aria2c_daemon.log", "magnetio_scraper.log", "uploads.log")

	st, err := store.Open(ctx, cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	authz := auth.New(cfg)
	authz.WarnIfUnrestricted()

	reg := settings.NewRegistry()
	setStore := settings.NewStore(cfg.DataDir, filepath.Join(".", ".env"), cfg.SettingsWriteEnv, cfg.SettingsEncryptionKey, reg)
	setMgr, err := settings.NewManager(cfg, reg, setStore)
	if err != nil {
		slog.Warn("could not load settings manager", "err", err)
	}

	mtConfig := tg.MTProtoConfig{
		APIID:                     cfg.APIID,
		APIHash:                   cfg.APIHash,
		BotToken:                  cfg.BotToken,
		DataDir:                   cfg.DataDir,
		UploadThreads:             cfg.TGUploadThreads,
		DownloadThreads:           cfg.TGDownloadThreads,
		MaxInFlightUploadChunks:   cfg.TGMaxInFlightUploadChunks,
		MaxInFlightDownloadChunks: cfg.TGMaxInFlightDownloadChunks,
	}
	client := tg.NewMTProto(mtConfig, st.DB())

	keys := upload.NewKeys(cfg)
	hosts := upload.NewHosts(cfg, keys)
	trackers := torrent.NewTrackers(cfg.DataDir)
	aria := torrent.NewAria2(cfg, trackers)
	search := torrent.NewMagnetio(cfg)
	lim := pacing.NewTelegramLimiter()
	runner := dl.NewRunner(cfg, keys)

	deps := &jobs.Deps{
		Cfg: cfg, Store: st, TG: client, Keys: keys, Hosts: hosts, Runner: runner,
		Aria: aria,
	}
	mgr := jobs.NewManager(deps, lim)
	if setMgr != nil {
		registerLiveSettingsHooks(setMgr, cfg, mgr, aria)
	}

	app := bot.New(bot.Deps{
		Cfg:         cfg,
		Auth:        authz,
		Store:       st,
		Mgr:         mgr,
		Keys:        keys,
		Hosts:       hosts,
		Search:      search,
		Lim:         lim,
		Runner:      runner,
		SettingsMgr: setMgr,
	}, client)
	app.RegisterWithMTProto(client)

	go search.Start(ctx)
	go func() {
		if err := aria.Start(ctx); err != nil {
			slog.Warn("aria2 daemon unavailable", "err", err)
		}
	}()

	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("start job manager: %w", err)
	}

	go func() {
		select {
		case <-client.Ready():
		case <-ctx.Done():
			return
		}
		for attempt := 1; attempt <= 10; attempt++ {
			if err := client.SetCommands(ctx, commands()); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		if cfg.HasOwner && cfg.OwnerID != 0 {
			_ = client.SetChatCommands(ctx, cfg.OwnerID, ownerCommands())
		}
	}()

	slog.Info("bot is active and listening for messages")
	if err := client.Start(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("mtproto client: %w", err)
	}

	slog.Info("shutting down")
	app.Stop()
	mgr.Stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	aria.Stop(shutdownCtx)
	search.Stop()
	if err := ctx.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func commands() []tg.Command {
	return []tg.Command{
		{Name: "m", Description: "Mirror to hosts (-to, -tg, -uz)"},
		{Name: "gofile", Description: "Mirror to GoFile or download GoFile link (-tg, -uz)"},
		{Name: "fileditch", Description: "Mirror to FileDitch (-tg, -uz)"},
		{Name: "pixeldrain", Description: "Mirror to Pixeldrain (-tg, -uz)"},
		{Name: "dl", Description: "Download URLs (auto-detects site/backend)"},
		{Name: "aria", Description: "Download link or torrent using aria2"},
		{Name: "tor", Description: "Download torrent or magnet link"},
		{Name: "ts", Description: "Search torrents across indexers"},
		{Name: "gdl", Description: "Download URLs using gallery-dl"},
		{Name: "cdl", Description: "Download URLs using cyberdrop-dl"},
		{Name: "mega", Description: "Download file or folder from MEGA"},
		{Name: "cookies", Description: "Manage your cookies for gallery-dl, cyberdrop-dl and umd"},
		{Name: "gd2tg", Description: "Download Google Drive link to Telegram"},
		{Name: "unzip", Description: "Download & extract an archive"},
		{Name: "rename", Description: "Rename media files"},
		{Name: "status", Description: "Show active tasks"},
		{Name: "cancel", Description: "Cancel active or queued jobs"},
		{Name: "help", Description: "Show the help guide"},
		{Name: "start", Description: "Start the bot"},
	}
}

func initMemoryLimit(cfg *config.Config) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	var limitBytes int64
	if cfg.MemoryLimitMB > 0 {
		limitBytes = cfg.MemoryLimitMB << 20
	} else {
		limit := readCgroupMemoryLimit()
		if limit > 0 {
			limitBytes = int64(float64(limit) * 0.75)
		}
	}
	if limitBytes > 0 {
		debug.SetMemoryLimit(limitBytes)
		slog.Info("set runtime memory limit", "bytes", limitBytes, "mb", limitBytes>>20)
	}
}

func readCgroupMemoryLimit() int64 {
	paths := []string{
		"/sys/fs/cgroup/memory.max",
		"/sys/fs/cgroup/memory/memory.limit_in_bytes",
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(data))
		if s == "max" || s == "" {
			continue
		}
		if val, err := strconv.ParseInt(s, 10, 64); err == nil && val > 0 && val < (1<<62) {
			return val
		}
	}
	return 0
}

func ownerCommands() []tg.Command {
	cmds := commands()
	return append(cmds,
		tg.Command{Name: "settings", Description: "Configure bot settings"},
		tg.Command{Name: "restart", Description: "Restart bot container"},
	)
}

func registerLiveSettingsHooks(setMgr *settings.Manager, cfg *config.Config, mgr *jobs.Manager, aria *torrent.Aria2) {
	setMgr.RegisterHook("LOG_LEVEL", func(ctx context.Context, c *config.Config, key, val string) error {
		var lvl slog.Level
		switch strings.ToUpper(val) {
		case "DEBUG":
			lvl = slog.LevelDebug
		case "INFO":
			lvl = slog.LevelInfo
		case "WARNING":
			lvl = slog.LevelWarn
		case "ERROR":
			lvl = slog.LevelError
		default:
			return fmt.Errorf("invalid log level: %s", val)
		}
		c.LogLevel = val
		if c.LogLevelVar != nil {
			c.LogLevelVar.Set(lvl)
		}
		return nil
	})
	setMgr.RegisterHook("TG_MAX_CONCURRENT_DOWNLOADS", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return errors.New("must be >= 1")
		}
		c.MaxConcurrentDL = n
		mgr.SetMaxConcurrentDL(n)
		return nil
	})
	setMgr.RegisterHook("TG_MAX_CONCURRENT_UPLOADS", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return errors.New("must be >= 1")
		}
		c.MaxConcurrentUL = n
		mgr.SetMaxConcurrentUL(n)
		return nil
	})
	setMgr.RegisterHook("TG_MAX_CONCURRENT_HEAVY", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return errors.New("must be >= 1")
		}
		c.MaxConcurrentHeavy = n
		mgr.SetMaxConcurrentHeavy(n)
		return nil
	})
	setMgr.RegisterHook("TG_ALBUM_MAX_BYTES", func(ctx context.Context, c *config.Config, key, val string) error {
		b, err := settings.ParseBytes(val)
		if err != nil || b < 1 {
			return errors.New("invalid album max bytes")
		}
		c.AlbumMaxTotalBytes = b
		mgr.SetAlbumMaxTotalBytes(b)
		return nil
	})
	setMgr.RegisterHook("GLOBAL_DOWNLOAD_SPEED_LIMIT", func(ctx context.Context, c *config.Config, key, val string) error {
		c.SetGlobalSpeedLimit(val)
		if aria != nil {
			return aria.ChangeGlobalSpeedLimit(ctx, val)
		}
		return nil
	})
	setMgr.RegisterHook("AUTHORIZED_USER_IDS", func(ctx context.Context, c *config.Config, key, val string) error {
		ids, err := settings.ParseIDList(val)
		if err != nil {
			return err
		}
		c.SetAuthorizedIDs(ids)
		return nil
	})
	setMgr.RegisterHook("MIRROR_HOSTS", func(ctx context.Context, c *config.Config, key, val string) error {
		if _, err := upload.ParseHosts(val); err != nil {
			return err
		}
		c.MirrorHosts = val
		return nil
	})
	setMgr.RegisterHook("MIRROR_RETRIES", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 0 || n > 10 {
			return errors.New("must be between 0 and 10")
		}
		c.MirrorRetries = n
		return nil
	})
	setMgr.RegisterHook("PIN_STATUS_MESSAGE", func(ctx context.Context, c *config.Config, key, val string) error {
		b, err := settings.ParseBool(val)
		if err != nil {
			return err
		}
		c.PinStatusMessage = b
		return nil
	})
	setMgr.RegisterHook("MIN_FREE_DISK_BYTES", func(ctx context.Context, c *config.Config, key, val string) error {
		b, err := settings.ParseBytes(val)
		if err != nil || b < 0 {
			return errors.New("invalid min free disk bytes")
		}
		c.MinFreeDiskBytes = b
		mgr.RecalibrateDisk()
		return nil
	})
	setMgr.RegisterHook("MAX_TOTAL_DOWNLOADS_BYTES", func(ctx context.Context, c *config.Config, key, val string) error {
		if strings.TrimSpace(val) == "" {
			c.HasMaxTotalDownloads = false
			c.MaxTotalDownloadsB = 0
			mgr.RecalibrateDisk()
			return nil
		}
		b, err := settings.ParseBytes(val)
		if err != nil || b < 0 {
			return errors.New("invalid max total downloads bytes")
		}
		c.MaxTotalDownloadsB = b
		c.HasMaxTotalDownloads = true
		mgr.RecalibrateDisk()
		return nil
	})
	setMgr.RegisterHook("MAX_JOBS_PER_CHAT", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return errors.New("must be >= 1")
		}
		c.MaxJobsPerChat = n
		return nil
	})
	setMgr.RegisterHook("UMD_ENABLED", func(ctx context.Context, c *config.Config, key, val string) error {
		b, err := settings.ParseBool(val)
		if err != nil {
			return err
		}
		c.SetUMDEnabled(b)
		return nil
	})
	setMgr.RegisterHook("MAX_EXTRACT_BYTES", func(ctx context.Context, c *config.Config, key, val string) error {
		b, err := settings.ParseBytes(val)
		if err != nil || b < 0 {
			return errors.New("invalid max extract bytes")
		}
		c.MaxExtractBytes = b
		return nil
	})
	setMgr.RegisterHook("MAX_EXTRACT_FILES", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return errors.New("must be >= 1")
		}
		c.MaxExtractFiles = n
		return nil
	})
	setMgr.RegisterHook("SEARCH_LIMIT", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return errors.New("must be >= 1")
		}
		c.SearchLimit = n
		return nil
	})
	setMgr.RegisterHook("PIXELDRAIN_API_KEY", func(ctx context.Context, c *config.Config, key, val string) error {
		c.PixeldrainAPIKey = val
		return nil
	})
	setMgr.RegisterHook("PIXELDRAIN_DOMAIN", func(ctx context.Context, c *config.Config, key, val string) error {
		c.PixeldrainDomain = val
		return nil
	})
	setMgr.RegisterHook("GOFILE_API_KEY", func(ctx context.Context, c *config.Config, key, val string) error {
		c.GofileAPIKey = val
		return nil
	})
	setMgr.RegisterHook("ALLOW_SHARED_UPLOAD_KEYS", func(ctx context.Context, c *config.Config, key, val string) error {
		b, err := settings.ParseBool(val)
		if err != nil {
			return err
		}
		c.AllowSharedKeys = b
		return nil
	})
	setMgr.RegisterHook("ALLOW_PRIVATE_NETWORK_URLS", func(ctx context.Context, c *config.Config, key, val string) error {
		b, err := settings.ParseBool(val)
		if err != nil {
			return err
		}
		c.AllowPrivateURLs = b
		return nil
	})
	setMgr.RegisterHook("RENAME_MAX_BATCH", func(ctx context.Context, c *config.Config, key, val string) error {
		n, err := strconv.Atoi(val)
		if err != nil || n < 1 {
			return errors.New("must be >= 1")
		}
		c.RenameMaxBatch = n
		return nil
	})
	setMgr.RegisterHook("RENAME_SESSION_TTL", func(ctx context.Context, c *config.Config, key, val string) error {
		d, err := settings.ParseDuration(val)
		if err != nil {
			return err
		}
		c.RenameSessionTTL = d
		return nil
	})
}
