package config

import (
	"testing"
)

func TestUploadLimit(t *testing.T) {
	c := &Config{}
	want := int64(2000 * 1024 * 1024)
	if got := c.UploadLimit(); got != want {
		t.Errorf("upload limit = %d; want %d", got, want)
	}
}

func TestValidate(t *testing.T) {
	c := &Config{}
	if err := c.Validate(); err == nil {
		t.Errorf("expected error on empty config")
	}

	c.APIID = 12345
	c.APIHash = "abcdef"
	c.BotToken = "123456:ABC-DEF"
	if err := c.Validate(); err != nil {
		t.Errorf("unexpected error on valid config: %v", err)
	}
}

func TestParseIDList(t *testing.T) {
	ids := parseIDList("123, 456, invalid, 789 , ")
	if len(ids) != 3 || ids[0] != 123 || ids[1] != 456 || ids[2] != 789 {
		t.Errorf("parseIDList mismatch: got %v", ids)
	}
}

func TestPixeldrainDomain(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"pixeldrain.com", "pixeldrain.com"},
		{"pixeldra.in", "pixeldra.in"},
		{"PIXELDRA.IN", "pixeldra.in"},
		{"other.domain.com", "pixeldrain.com"},
		{"", "pixeldrain.com"},
	}
	for _, tc := range cases {
		if got := pixeldrainDomain(tc.in); got != tc.want {
			t.Errorf("pixeldrainDomain(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

func TestOwnerResolution(t *testing.T) {
	t.Run("explicit owner id", func(t *testing.T) {
		t.Setenv("OWNER_ID", "555")
		t.Setenv("AUTHORIZED_USER_IDS", "100,200")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.HasOwner || !cfg.HasExplicitOwner || cfg.OwnerID != 555 {
			t.Errorf("got (%v, %v, %d); want (true, true, 555)", cfg.HasOwner, cfg.HasExplicitOwner, cfg.OwnerID)
		}
	})

	t.Run("fallback to first authorized user", func(t *testing.T) {
		t.Setenv("OWNER_ID", "")
		t.Setenv("AUTHORIZED_USER_IDS", "100,200")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.HasOwner || cfg.HasExplicitOwner || cfg.OwnerID != 100 {
			t.Errorf("got (%v, %v, %d); want (true, false, 100)", cfg.HasOwner, cfg.HasExplicitOwner, cfg.OwnerID)
		}
	})

	t.Run("no owner and no authorized", func(t *testing.T) {
		t.Setenv("OWNER_ID", "")
		t.Setenv("AUTHORIZED_USER_IDS", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HasOwner || cfg.HasExplicitOwner || cfg.OwnerID != 0 {
			t.Errorf("got (%v, %v, %d); want (false, false, 0)", cfg.HasOwner, cfg.HasExplicitOwner, cfg.OwnerID)
		}
	})
}

func TestUploadThreadsConfig(t *testing.T) {
	cases := []struct {
		name string
		val  string
		want int
	}{
		{name: "default", val: "", want: 4},
		{name: "valid_1", val: "1", want: 1},
		{name: "valid_8", val: "8", want: 8},
		{name: "valid_16", val: "16", want: 16},
		{name: "clamp_zero", val: "0", want: 4},
		{name: "clamp_negative", val: "-5", want: 4},
		{name: "clamp_high", val: "64", want: 16},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_UPLOAD_THREADS", tc.val)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.TGUploadThreads != tc.want {
				t.Fatalf("TGUploadThreads = %d; want %d", cfg.TGUploadThreads, tc.want)
			}
		})
	}
}

func TestDownloadThreadsConfig(t *testing.T) {
	cases := []struct {
		name string
		val  string
		want int
	}{
		{name: "default", val: "", want: 4},
		{name: "valid_1", val: "1", want: 1},
		{name: "valid_12", val: "12", want: 12},
		{name: "valid_16", val: "16", want: 16},
		{name: "clamp_zero", val: "0", want: 4},
		{name: "clamp_negative", val: "-2", want: 4},
		{name: "clamp_high", val: "32", want: 16},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TG_DOWNLOAD_THREADS", tc.val)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.TGDownloadThreads != tc.want {
				t.Fatalf("TGDownloadThreads = %d; want %d", cfg.TGDownloadThreads, tc.want)
			}
		})
	}
}

func TestMaxInFlightChunksConfig(t *testing.T) {
	cases := []struct {
		name string
		val  string
		want int
	}{
		{name: "default", val: "", want: 6},
		{name: "valid_1", val: "1", want: 1},
		{name: "valid_12", val: "12", want: 12},
		{name: "valid_32", val: "32", want: 32},
		{name: "clamp_zero", val: "0", want: 6},
		{name: "clamp_negative", val: "-3", want: 6},
		{name: "clamp_high", val: "99", want: 32},
	}
	for _, tc := range cases {
		t.Run("upload_"+tc.name, func(t *testing.T) {
			t.Setenv("TG_MAX_INFLIGHT_UPLOAD_CHUNKS", tc.val)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.TGMaxInFlightUploadChunks != tc.want {
				t.Fatalf("TGMaxInFlightUploadChunks = %d; want %d", cfg.TGMaxInFlightUploadChunks, tc.want)
			}
		})
		t.Run("download_"+tc.name, func(t *testing.T) {
			t.Setenv("TG_MAX_INFLIGHT_DOWNLOAD_CHUNKS", tc.val)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.TGMaxInFlightDownloadChunks != tc.want {
				t.Fatalf("TGMaxInFlightDownloadChunks = %d; want %d", cfg.TGMaxInFlightDownloadChunks, tc.want)
			}
		})
	}
}
