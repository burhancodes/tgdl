package tg

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	_ "modernc.org/sqlite"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/fileid"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestPeerStoreResolve(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "test_peers.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ps := NewPeerStore(db)

	uPeer, ok := ps.Resolve(123456)
	if ok {
		t.Fatal("expected ok to be false for uncached user")
	}
	if u, ok := uPeer.(*tg.InputPeerUser); !ok || u.UserID != 123456 {
		t.Fatalf("unexpected user peer: %+v", uPeer)
	}

	cPeer, ok := ps.Resolve(-1001234567890)
	if ok {
		t.Fatal("expected ok to be false for uncached channel")
	}
	if ch, ok := cPeer.(*tg.InputPeerChannel); !ok || ch.ChannelID != 1234567890 {
		t.Fatalf("unexpected channel peer: %+v", cPeer)
	}

	chatPeer, ok := ps.Resolve(-98765)
	if !ok {
		t.Fatal("expected ok to be true for basic chat")
	}
	if chat, ok := chatPeer.(*tg.InputPeerChat); !ok || chat.ChatID != 98765 {
		t.Fatalf("unexpected chat peer: %+v", chatPeer)
	}

	ps.Save(123456, 999888, "user")
	ps.Save(-1001234567890, 777666, "channel")

	uPeer2, ok := ps.Resolve(123456)
	if !ok {
		t.Fatal("expected ok to be true for cached user")
	}
	if u, ok := uPeer2.(*tg.InputPeerUser); !ok || u.UserID != 123456 || u.AccessHash != 999888 {
		t.Fatalf("unexpected cached user peer: %+v", uPeer2)
	}

	cPeer2, ok := ps.Resolve(-1001234567890)
	if !ok {
		t.Fatal("expected ok to be true for cached channel")
	}
	if ch, ok := cPeer2.(*tg.InputPeerChannel); !ok || ch.ChannelID != 1234567890 || ch.AccessHash != 777666 {
		t.Fatalf("unexpected cached channel peer: %+v", cPeer2)
	}

	ps2 := NewPeerStore(db)
	uPeer3, ok := ps2.Resolve(123456)
	if !ok {
		t.Fatal("expected ok to be true from reloaded db")
	}
	if u, ok := uPeer3.(*tg.InputPeerUser); !ok || u.UserID != 123456 || u.AccessHash != 999888 {
		t.Fatalf("unexpected reloaded user peer: %+v", uPeer3)
	}
}

func TestPeerStoreIngest(t *testing.T) {
	ps := NewPeerStore(nil)

	entities := tg.Entities{
		Users: map[int64]*tg.User{
			100: {ID: 100, AccessHash: 555},
			101: {ID: 101, AccessHash: 777, Min: true},
		},
		Channels: map[int64]*tg.Channel{
			200: {ID: 200, AccessHash: 666},
			201: {ID: 201, AccessHash: 888, Min: true},
		},
		Chats: map[int64]*tg.Chat{
			300: {ID: 300},
		},
	}
	ps.Ingest(entities)

	uPeer, ok := ps.Resolve(100)
	if !ok {
		t.Fatal("expected user to be resolved")
	}
	if u, ok := uPeer.(*tg.InputPeerUser); !ok || u.AccessHash != 555 {
		t.Fatalf("unexpected user peer: %+v", uPeer)
	}

	uPeerMin, ok := ps.Resolve(101)
	if !ok {
		t.Fatal("expected min user to be resolved")
	}
	if u, ok := uPeerMin.(*tg.InputPeerUser); !ok || u.AccessHash != 777 {
		t.Fatalf("unexpected min user peer: %+v", uPeerMin)
	}

	cPeer, ok := ps.Resolve(-1000000000200)
	if !ok {
		t.Fatal("expected channel to be resolved")
	}
	if ch, ok := cPeer.(*tg.InputPeerChannel); !ok || ch.ChannelID != 200 || ch.AccessHash != 666 {
		t.Fatalf("unexpected channel peer: %+v", cPeer)
	}

	cPeerMin, ok := ps.Resolve(-1000000000201)
	if !ok {
		t.Fatal("expected min channel to be resolved")
	}
	if ch, ok := cPeerMin.(*tg.InputPeerChannel); !ok || ch.ChannelID != 201 || ch.AccessHash != 888 {
		t.Fatalf("unexpected min channel peer: %+v", cPeerMin)
	}

	chatPeer, ok := ps.Resolve(-300)
	if !ok {
		t.Fatal("expected chat to be resolved")
	}
	if ch, ok := chatPeer.(*tg.InputPeerChat); !ok || ch.ChatID != 300 {
		t.Fatalf("unexpected chat peer: %+v", chatPeer)
	}
}

func TestBuildMarkup(t *testing.T) {
	m := &MTProto{}

	fr, err := m.buildMarkup(SendOpts{ForceReply: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fr.(*tg.ReplyKeyboardForceReply); !ok {
		t.Fatalf("expected ForceReply markup, got %T", fr)
	}

	kb := Keyboard{
		{
			{Text: "Link", URL: "https://example.com"},
			{Text: "Button", Data: "btn_data"},
		},
	}
	rm, err := m.buildMarkup(SendOpts{Keyboard: kb})
	if err != nil {
		t.Fatal(err)
	}
	rim, ok := rm.(*tg.ReplyInlineMarkup)
	if !ok {
		t.Fatalf("expected ReplyInlineMarkup, got %T", rm)
	}
	if len(rim.Rows) != 1 || len(rim.Rows[0].Buttons) != 2 {
		t.Fatalf("unexpected row structure: %+v", rim.Rows)
	}
	b1 := rim.Rows[0].Buttons[0]
	if b1.Text != "Link" {
		t.Fatalf("unexpected text: %s", b1.Text)
	}
	if u, ok := b1.Type.(*tg.InlineButtonTypeURL); !ok || u.URL != "https://example.com" {
		t.Fatalf("unexpected button type: %+v", b1.Type)
	}
	b2 := rim.Rows[0].Buttons[1]
	if b2.Text != "Button" {
		t.Fatalf("unexpected text: %s", b2.Text)
	}
	if c, ok := b2.Type.(*tg.InlineButtonTypeCallback); !ok || string(c.Data) != "btn_data" {
		t.Fatalf("unexpected button type: %+v", b2.Type)
	}
}

func TestExtractMessageIDs(t *testing.T) {
	updShort := &tg.UpdateShortSentMessage{ID: 42}
	if id := extractMessageID(updShort); id != 42 {
		t.Fatalf("expected 42, got %d", id)
	}

	updMsg := &tg.UpdateShortMessage{ID: 43}
	if id := extractMessageID(updMsg); id != 43 {
		t.Fatalf("expected 43, got %d", id)
	}

	upds := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message: &tg.Message{ID: 101},
			},
			&tg.UpdateNewChannelMessage{
				Message: &tg.Message{ID: 102},
			},
		},
	}
	ids := extractMessageIDs(upds)
	if len(ids) != 2 || ids[0] != 101 || ids[1] != 102 {
		t.Fatalf("unexpected message ids: %+v", ids)
	}
	if id := extractMessageID(upds); id != 101 {
		t.Fatalf("expected 101, got %d", id)
	}
}

func TestMapError(t *testing.T) {
	m := &MTProto{}

	tests := []struct {
		name        string
		in          error
		wantFlood   int
		wantPremium bool
		wantBadReq  string
		wantServer  *ServerError
		wantSameErr bool
	}{
		{
			name:      "flood_wait_35",
			in:        &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_35"},
			wantFlood: 35,
		},
		{
			name:      "flood_wait_5",
			in:        &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_5"},
			wantFlood: 5,
		},
		{
			name:        "flood_premium_wait_raw_struct",
			in:          &tgerr.Error{Code: 420, Message: "FLOOD_PREMIUM_WAIT_12"},
			wantFlood:   12,
			wantPremium: true,
		},
		{
			name:        "flood_premium_wait_parsed",
			in:          tgerr.New(420, "FLOOD_PREMIUM_WAIT_8"),
			wantFlood:   8,
			wantPremium: true,
		},
		{
			name:       "rpc_call_fail_500",
			in:         &tgerr.Error{Code: 500, Message: "RPC_CALL_FAIL", Type: "RPC_CALL_FAIL"},
			wantServer: &ServerError{Code: 500, Message: "RPC_CALL_FAIL"},
		},
		{
			name:       "no_workers_running_500",
			in:         &tgerr.Error{Code: 500, Message: "No workers running"},
			wantServer: &ServerError{Code: 500, Message: "No workers running"},
		},
		{
			name:       "no_workers_running_400",
			in:         &tgerr.Error{Code: 400, Message: "No workers running"},
			wantServer: &ServerError{Code: 400, Message: "No workers running"},
		},
		{
			name:       "internal_500",
			in:         &tgerr.Error{Code: 500, Message: "INTERNAL"},
			wantServer: &ServerError{Code: 500, Message: "INTERNAL"},
		},
		{
			name:       "interdc_call_error",
			in:         &tgerr.Error{Code: 500, Message: "INTERDC_2_CALL_ERROR"},
			wantServer: &ServerError{Code: 500, Message: "INTERDC_2_CALL_ERROR"},
		},
		{
			name:       "rpc_mcget_fail",
			in:         &tgerr.Error{Code: 500, Message: "RPC_MCGET_FAIL"},
			wantServer: &ServerError{Code: 500, Message: "RPC_MCGET_FAIL"},
		},
		{
			name:       "worker_busy_too_long_retry",
			in:         &tgerr.Error{Code: 500, Message: "WORKER_BUSY_TOO_LONG_RETRY"},
			wantServer: &ServerError{Code: 500, Message: "WORKER_BUSY_TOO_LONG_RETRY"},
		},
		{
			name:       "timeout",
			in:         &tgerr.Error{Code: 500, Message: "TIMEOUT"},
			wantServer: &ServerError{Code: 500, Message: "TIMEOUT"},
		},
		{
			name:       "unknown_503",
			in:         &tgerr.Error{Code: 503, Message: "SERVICE_UNAVAILABLE"},
			wantServer: &ServerError{Code: 503, Message: "SERVICE_UNAVAILABLE"},
		},
		{
			name:       "transport_flood_protocol_err",
			in:         &codec.ProtocolErr{Code: codec.CodeTransportFlood},
			wantServer: &ServerError{Code: 429, Message: "TRANSPORT_FLOOD (-429)"},
		},
		{
			name:       "photo_invalid_dimensions_400",
			in:         &tgerr.Error{Code: 400, Message: "PHOTO_INVALID_DIMENSIONS"},
			wantBadReq: "PHOTO_INVALID_DIMENSIONS",
		},
		{
			name:       "chat_admin_required_400",
			in:         &tgerr.Error{Code: 400, Message: "CHAT_ADMIN_REQUIRED"},
			wantBadReq: "CHAT_ADMIN_REQUIRED",
		},
		{
			name:        "non_rpc_error",
			in:          errors.New("io timeout"),
			wantSameErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := m.mapError(tc.in)
			if tc.wantSameErr {
				if got != tc.in {
					t.Fatalf("expected standard error to remain untouched, got %v", got)
				}
				return
			}
			if tc.wantFlood > 0 {
				var fe *FloodError
				if !errors.As(got, &fe) || fe.Seconds != tc.wantFlood || fe.Premium != tc.wantPremium {
					t.Fatalf("expected FloodError{Seconds:%d, Premium:%v}, got %T (%v)", tc.wantFlood, tc.wantPremium, got, got)
				}
				if _, isSrv := IsServerError(got); isSrv {
					t.Fatalf("flood error should not be ServerError")
				}
				if _, isBad := IsBadRequest(got); isBad {
					t.Fatalf("flood error should not be BadRequestError")
				}
				return
			}
			if tc.wantServer != nil {
				se, ok := IsServerError(got)
				if !ok {
					t.Fatalf("expected ServerError, got %T (%v)", got, got)
				}
				if se.Code != tc.wantServer.Code || se.Message != tc.wantServer.Message {
					t.Fatalf("got ServerError{%d, %q}, want {%d, %q}", se.Code, se.Message, tc.wantServer.Code, tc.wantServer.Message)
				}
				if _, isBad := IsBadRequest(got); isBad {
					t.Fatalf("ServerError must not match IsBadRequest")
				}
				return
			}
			msg, ok := IsBadRequest(got)
			if !ok || msg != tc.wantBadReq {
				t.Fatalf("expected bad request %q, got msg=%q ok=%v err=%v", tc.wantBadReq, msg, ok, got)
			}
			if _, isSrv := IsServerError(got); isSrv {
				t.Fatalf("BadRequestError must not match IsServerError")
			}
		})
	}
}

func TestUploadProgressTracker(t *testing.T) {
	var current, total int64
	upt := &uploadProgressTracker{
		fn: func(c, tot int64) {
			current = c
			total = tot
		},
		total: 200,
	}

	err := upt.Chunk(context.Background(), uploader.ProgressState{Uploaded: 50, Total: 200})
	if err != nil {
		t.Fatal(err)
	}
	if current != 50 || total != 200 {
		t.Fatalf("expected current 50, total 200, got current=%d total=%d", current, total)
	}
	_ = time.Second
}

func TestParseHTMLAndEntities(t *testing.T) {
	text := `<b>Task #a7fb60fd</b>

<blockquote>• <b>Status</b>: <code>DOWNLOADING</code>
• <b>Target</b>:
<code>mirror_tg:Gemma3-1B-IT_multi-prefill-seq_q4_ekv2048.task</code>
• <b>Auto Split</b>: <code>Enabled (2GB)</code>
</blockquote>
<b>Downloader</b>
<blockquote>• <b>Engine</b>: <code>Telegram</code>
• <b>Progress</b>: <code>1.2%</code> <code>[○○○○○○○○○○○○]</code>
• <b>Downloaded</b>: <code>6.50MB / 528.97MB</code>
• <b>Speed</b>: <code>1.06MB/s</code>
• <b>Current</b>:
<code>Gemma3-1B-IT_multi-prefill-seq_q4_ekv2048.task</code>
</blockquote>
<b>System</b>
<blockquote>• <b>CPU / RAM</b>: <code>9.3% / 27.7%</code>
• <b>Disk Free</b>: <code>120.90GB</code>
• <b>Network</b>: <code>↑159.09KB ↓5.67MB</code>
• <b>Uptime</b>: <code>9d9h56m35s</code>
</blockquote>`

	msg, entities, err := parseHTML(text)
	if err != nil {
		t.Fatalf("parseHTML failed: %v", err)
	}
	if len(entities) == 0 {
		t.Fatal("expected entities to be extracted")
	}

	for i := 1; i < len(entities); i++ {
		prev := entities[i-1]
		curr := entities[i]
		if curr.GetOffset() < prev.GetOffset() {
			t.Fatalf("entities not sorted by offset: [%d] off=%d < [%d] off=%d", i, curr.GetOffset(), i-1, prev.GetOffset())
		}
	}

	if entities[0].GetOffset() != 0 || entities[0].GetLength() != 14 {
		t.Fatalf("first bold entity corrupted: offset=%d len=%d", entities[0].GetOffset(), entities[0].GetLength())
	}

	u16 := utf16.Encode([]rune(msg))
	for i, ent := range entities {
		off := ent.GetOffset()
		l := ent.GetLength()
		sub := u16[off : off+l]
		if len(sub) == 0 {
			t.Fatalf("entity [%d] has zero length", i)
		}
		if sub[0] == ' ' || sub[0] == '\n' || sub[0] == '\t' || sub[0] == '\r' {
			t.Fatalf("entity [%d] has leading whitespace: %q", i, string(utf16.Decode(sub)))
		}
		if sub[len(sub)-1] == ' ' || sub[len(sub)-1] == '\n' || sub[len(sub)-1] == '\t' || sub[len(sub)-1] == '\r' {
			t.Fatalf("entity [%d] has trailing whitespace: %q", i, string(utf16.Decode(sub)))
		}
	}
}

func TestParseHTMLTrailingNewlineInBlockquote(t *testing.T) {
	text := "<b>Task #faa4cc70 Queued</b>\n\n<blockquote>• <b>Status</b>: <code>QUEUED</code>\n• <b>Target</b>:\n<code>mirror_tg:Gemma3-1B-IT_multi-prefill-seq_q4_ekv2048.task</code>\n</blockquote>"
	msg, entities, err := parseHTML(text)
	if err != nil {
		t.Fatalf("parseHTML failed: %v", err)
	}
	u16 := utf16.Encode([]rune(msg))
	for i, ent := range entities {
		off := ent.GetOffset()
		l := ent.GetLength()
		sub := u16[off : off+l]
		if sub[len(sub)-1] == '\n' || sub[len(sub)-1] == ' ' {
			t.Fatalf("entity [%d] has trailing whitespace: %q", i, string(utf16.Decode(sub)))
		}
	}
}

func TestNewMTProtoConfigAndUploader(t *testing.T) {
	mDefault := NewMTProto(MTProtoConfig{APIID: 1, APIHash: "hash", BotToken: "1:tok"}, nil)
	if mDefault.cfg.UploadThreads != defaultUploadThreads {
		t.Fatalf("default UploadThreads = %d; want %d", mDefault.cfg.UploadThreads, defaultUploadThreads)
	}
	if mDefault.cfg.DownloadThreads != defaultDownloadThreads {
		t.Fatalf("default DownloadThreads = %d; want %d", mDefault.cfg.DownloadThreads, defaultDownloadThreads)
	}
	if mDefault.cfg.MaxInFlightUploadChunks != defaultMaxInFlightUploadChunks {
		t.Fatalf("default MaxInFlightUploadChunks = %d; want %d", mDefault.cfg.MaxInFlightUploadChunks, defaultMaxInFlightUploadChunks)
	}
	if mDefault.cfg.MaxInFlightDownloadChunks != defaultMaxInFlightDownloadChunks {
		t.Fatalf("default MaxInFlightDownloadChunks = %d; want %d", mDefault.cfg.MaxInFlightDownloadChunks, defaultMaxInFlightDownloadChunks)
	}
	if mDefault.cfg.NoUpdates {
		t.Fatal("expected NoUpdates to default to false")
	}
	if mDefault.guard == nil {
		t.Fatal("expected non-nil rpcGuard")
	}
	if mDefault.newUploader() == nil {
		t.Fatal("expected non-nil uploader")
	}

	mCustom := NewMTProto(MTProtoConfig{
		APIID:                     1,
		APIHash:                   "hash",
		BotToken:                  "1:tok",
		UploadThreads:             8,
		DownloadThreads:           12,
		MaxInFlightUploadChunks:   10,
		MaxInFlightDownloadChunks: 14,
		NoUpdates:                 true,
	}, nil)
	if mCustom.cfg.UploadThreads != 8 {
		t.Fatalf("custom UploadThreads = %d; want 8", mCustom.cfg.UploadThreads)
	}
	if mCustom.cfg.DownloadThreads != 12 {
		t.Fatalf("custom DownloadThreads = %d; want 12", mCustom.cfg.DownloadThreads)
	}
	if mCustom.cfg.MaxInFlightUploadChunks != 10 {
		t.Fatalf("custom MaxInFlightUploadChunks = %d; want 10", mCustom.cfg.MaxInFlightUploadChunks)
	}
	if mCustom.cfg.MaxInFlightDownloadChunks != 14 {
		t.Fatalf("custom MaxInFlightDownloadChunks = %d; want 14", mCustom.cfg.MaxInFlightDownloadChunks)
	}
	if !mCustom.cfg.NoUpdates {
		t.Fatal("expected NoUpdates to be true")
	}
	if mCustom.newUploader() == nil {
		t.Fatal("expected non-nil uploader for custom config")
	}
}

func TestNewMTProtoDownloadOptionsAndSchedulerWiring(t *testing.T) {
	clamped := normalizeMTProtoConfig(MTProtoConfig{
		UploadThreads:             99,
		DownloadThreads:           99,
		MaxInFlightUploadChunks:   99,
		MaxInFlightDownloadChunks: 99,
		UploadChunkRate:           -1,
		DownloadChunkRate:         -1,
	})
	if clamped.UploadThreads != maxUploadThreads {
		t.Fatalf("clamped UploadThreads = %d; want %d", clamped.UploadThreads, maxUploadThreads)
	}
	if clamped.DownloadThreads != maxDownloadThreads {
		t.Fatalf("clamped DownloadThreads = %d; want %d", clamped.DownloadThreads, maxDownloadThreads)
	}
	if clamped.MaxInFlightUploadChunks != maxInFlightChunks {
		t.Fatalf("clamped MaxInFlightUploadChunks = %d; want %d", clamped.MaxInFlightUploadChunks, maxInFlightChunks)
	}
	if clamped.MaxInFlightDownloadChunks != maxInFlightChunks {
		t.Fatalf("clamped MaxInFlightDownloadChunks = %d; want %d", clamped.MaxInFlightDownloadChunks, maxInFlightChunks)
	}
	if clamped.UploadChunkRate != 0 || clamped.DownloadChunkRate != 0 {
		t.Fatalf("expected negative rates clamped to 0, got %v / %v", clamped.UploadChunkRate, clamped.DownloadChunkRate)
	}

	cfg := normalizeMTProtoConfig(MTProtoConfig{
		APIID:                     1,
		APIHash:                   "hash",
		BotToken:                  "1:tok",
		UploadThreads:             6,
		DownloadThreads:           12,
		MaxInFlightUploadChunks:   8,
		MaxInFlightDownloadChunks: 10,
		NoUpdates:                 true,
	})
	dispatcher := tg.NewUpdateDispatcher()
	guard := newRPCGuard(rpcGuardOptions{
		maxInFlightUpload:   cfg.MaxInFlightUploadChunks,
		maxInFlightDownload: cfg.MaxInFlightDownloadChunks,
	})
	opts := buildTelegramOptions(cfg, &dispatcher, guard)
	if opts.FileDCRegularOnly {
		t.Fatal("expected FileDCRegularOnly to be false")
	}
	if !opts.AllowCDN {
		t.Fatal("expected AllowCDN to be true")
	}
	if opts.UploadPoolSize != uploadPoolSize {
		t.Fatalf("UploadPoolSize = %d; want %d", opts.UploadPoolSize, uploadPoolSize)
	}
	if opts.FilePoolSize != filePoolSize {
		t.Fatalf("FilePoolSize = %d; want %d", opts.FilePoolSize, filePoolSize)
	}
	if len(opts.Middlewares) != 1 {
		t.Fatalf("Middlewares len = %d; want 1", len(opts.Middlewares))
	}
	if opts.DownloadScheduler == nil {
		t.Fatal("expected DownloadScheduler to be configured")
	}
	if opts.DownloadScheduler.Start != downloadSchedulerStart || opts.DownloadScheduler.Max != cfg.MaxInFlightDownloadChunks {
		t.Fatalf("DownloadScheduler = %+v; want Start=%d Max=%d", opts.DownloadScheduler, downloadSchedulerStart, cfg.MaxInFlightDownloadChunks)
	}

	m := NewMTProto(cfg, nil)
	dc2 := m.Client().DownloadScheduler(2)
	if dc2 == nil {
		t.Fatal("expected non-nil DownloadScheduler for DC 2")
	}
	if got := dc2.Snapshot().Window; got != downloadSchedulerStart {
		t.Fatalf("DC 2 initial window = %d; want %d", got, downloadSchedulerStart)
	}
	if dc2Again := m.Client().DownloadScheduler(2); dc2Again != dc2 {
		t.Fatal("expected cached DownloadScheduler instance for DC 2")
	}
	if dc4 := m.Client().DownloadScheduler(4); dc4 == nil || dc4 == dc2 {
		t.Fatal("expected distinct DownloadScheduler instance for DC 4")
	}
}

func TestDownloadBuilderFallbackAndThreads(t *testing.T) {
	cases := []struct {
		partSize  int
		requested int
		want      int
	}{
		{partSize: 512 * 1024, requested: 8, want: 2},
		{partSize: 512 * 1024, requested: 1, want: 1},
		{partSize: 512 * 1024, requested: 0, want: 2},
		{partSize: 256 * 1024, requested: 8, want: 4},
		{partSize: 0, requested: 4, want: 1},
	}
	for _, tc := range cases {
		got := fallbackDownloadThreads(tc.partSize, tc.requested)
		if got != tc.want {
			t.Fatalf("fallbackDownloadThreads(%d, %d) = %d; want %d", tc.partSize, tc.requested, got, tc.want)
		}
		if tc.partSize > 0 && got*tc.partSize > singleConnInFlightMaxBytes {
			t.Fatalf("in-flight budget exceeded for partSize=%d: %d", tc.partSize, got*tc.partSize)
		}
	}

	mNoClient := &MTProto{
		cfg:    normalizeMTProtoConfig(MTProtoConfig{DownloadThreads: 8}),
		rawAPI: tg.NewClient(stubInvoker{}),
	}
	b, err := mNoClient.newDownloadBuilder(context.Background(), &tg.InputDocumentFileLocation{ID: 1}, 2, "a.bin")
	if err != nil || b == nil {
		t.Fatalf("expected fallback builder when client is nil, got b=%v err=%v", b, err)
	}

	mEmpty := &MTProto{}
	if _, err := mEmpty.newDownloadBuilder(context.Background(), &tg.InputDocumentFileLocation{ID: 1}, 2, "a.bin"); err == nil {
		t.Fatal("expected error when both client and rawAPI are nil")
	}
}

func TestFallbackUploadThreads(t *testing.T) {
	cases := []struct {
		partSize int
		want     int
	}{
		{partSize: 128 * 1024, want: 8},
		{partSize: 256 * 1024, want: 4},
		{partSize: 512 * 1024, want: 2},
		{partSize: 0, want: 1},
	}
	for _, tc := range cases {
		got := fallbackUploadThreads(tc.partSize)
		if got != tc.want {
			t.Fatalf("fallbackUploadThreads(%d) = %d; want %d", tc.partSize, got, tc.want)
		}
		if tc.partSize > 0 && got*tc.partSize > singleConnInFlightMaxBytes {
			t.Fatalf("in-flight budget exceeded for partSize=%d: %d", tc.partSize, got*tc.partSize)
		}
	}
}

type stubInvoker struct {
	err error
}

func (s stubInvoker) Invoke(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
	return s.err
}

func TestTransportFloodAndFloodWaitLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	if !isTransportFlood(&codec.ProtocolErr{Code: codec.CodeTransportFlood}) {
		t.Fatal("expected CodeTransportFlood to be detected")
	}
	if !isTransportFlood(&codec.ProtocolErr{Code: -codec.CodeTransportFlood}) {
		t.Fatal("expected -CodeTransportFlood to be detected")
	}
	if !isTransportFlood(&tgerr.Error{Code: 429, Message: "TRANSPORT_FLOOD"}) {
		t.Fatal("expected TRANSPORT_FLOOD rpc error to be detected")
	}
	if isTransportFlood(errors.New("other error")) {
		t.Fatal("expected unrelated error not to match transport flood")
	}

	logConnDead(telegram.ConnDeadEvent{DC: 2, Kind: telegram.ConnKindData, Err: &codec.ProtocolErr{Code: codec.CodeTransportFlood}})
	if !strings.Contains(buf.String(), "transport flood (-429) disconnect") {
		t.Fatalf("expected transport flood disconnect log, got %q", buf.String())
	}

	buf.Reset()
	clk := newFakeClock()
	guard := newRPCGuard(rpcGuardOptions{
		maxInFlightUpload:   2,
		maxInFlightDownload: 2,
		maxConsecutive:      5,
		maxWait:             60 * time.Second,
		margin:              time.Second,
		nowFn:               clk.Now,
		sleepFn:             clk.Sleep,
	})
	invFlood := guard.Wrap(stubInvoker{err: &codec.ProtocolErr{Code: codec.CodeTransportFlood}})
	_ = invFlood.Invoke(context.Background(), &tg.UploadSaveBigFilePartRequest{}, nil)
	if !strings.Contains(buf.String(), "transport flood (-429)") || !strings.Contains(buf.String(), "method=upload.saveBigFilePart") {
		t.Fatalf("expected transport flood middleware log with method=upload.saveBigFilePart, got %q", buf.String())
	}

	buf.Reset()
	var waitOnce atomic.Bool
	invWait := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		if waitOnce.CompareAndSwap(false, true) {
			return &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_17"}
		}
		return nil
	}))
	_ = invWait.Invoke(context.Background(), &tg.UploadGetFileRequest{}, nil)
	if !strings.Contains(buf.String(), "flood wait burst") || !strings.Contains(buf.String(), "retry_after_s=17") || !strings.Contains(buf.String(), "method=upload.getFile") {
		t.Fatalf("expected flood wait burst log with retry_after_s=17 and method=upload.getFile, got %q", buf.String())
	}

	buf.Reset()
	invMig := guard.Wrap(stubInvoker{err: tgerr.New(303, "FILE_MIGRATE_4")})
	_ = invMig.Invoke(context.Background(), &tg.UploadGetFileRequest{}, nil)
	if !strings.Contains(buf.String(), "file migrate") || !strings.Contains(buf.String(), "target_dc=4") || !strings.Contains(buf.String(), "method=upload.getFile") {
		t.Fatalf("expected file migrate middleware log with target_dc=4 and method=upload.getFile, got %q", buf.String())
	}

	buf.Reset()
	var unknownOnce atomic.Bool
	invUnknown := guard.Wrap(funcInvoker(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		if unknownOnce.CompareAndSwap(false, true) {
			return &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_17"}
		}
		return nil
	}))
	_ = invUnknown.Invoke(context.Background(), nil, nil)
	if !strings.Contains(buf.String(), "method=unknown") {
		t.Fatalf("expected flood wait burst log with method=unknown, got %q", buf.String())
	}
}

func TestFileMigrateAndDownloadErrorLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	if dc, ok := extractFileMigrateDC(tgerr.New(303, "FILE_MIGRATE_4")); !ok || dc != 4 {
		t.Fatalf("extractFileMigrateDC(FILE_MIGRATE_4) = (%d, %v); want (4, true)", dc, ok)
	}
	if dc, ok := extractFileMigrateDC(&tgerr.Error{Code: 303, Message: "FILE_MIGRATE_2"}); !ok || dc != 2 {
		t.Fatalf("extractFileMigrateDC(FILE_MIGRATE_2) = (%d, %v); want (2, true)", dc, ok)
	}
	if _, ok := extractFileMigrateDC(errors.New("other error")); ok {
		t.Fatal("expected unrelated error not to match FILE_MIGRATE")
	}

	retry := logDownloadRetry("video.mp4", 2)
	retry(downloader.RetryEvent{Operation: "reader.chunk", Attempt: 1, Err: &codec.ProtocolErr{Code: codec.CodeTransportFlood}})
	if !strings.Contains(buf.String(), "transport flood (-429)") {
		t.Fatalf("expected transport flood retry log, got %q", buf.String())
	}

	buf.Reset()
	retry(downloader.RetryEvent{Operation: "reader.chunk", Attempt: 2, Err: &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_9"}})
	if !strings.Contains(buf.String(), "flood wait") || !strings.Contains(buf.String(), "retry_after_s=9") {
		t.Fatalf("expected flood wait retry log, got %q", buf.String())
	}

	buf.Reset()
	retry(downloader.RetryEvent{Operation: "reader.chunk", Attempt: 3, Err: tgerr.New(303, "FILE_MIGRATE_5")})
	if !strings.Contains(buf.String(), "file migrate") || !strings.Contains(buf.String(), "target_dc=5") {
		t.Fatalf("expected file migrate retry log, got %q", buf.String())
	}

	buf.Reset()
	logDownloadError("video.mp4", 2, &codec.ProtocolErr{Code: codec.CodeTransportFlood})
	if !strings.Contains(buf.String(), "transport flood (-429)") {
		t.Fatalf("expected transport flood error log, got %q", buf.String())
	}

	buf.Reset()
	logDownloadError("video.mp4", 2, &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_12"})
	if !strings.Contains(buf.String(), "flood wait") || !strings.Contains(buf.String(), "retry_after_s=12") {
		t.Fatalf("expected flood wait error log, got %q", buf.String())
	}

	buf.Reset()
	logDownloadError("video.mp4", 2, tgerr.New(303, "FILE_MIGRATE_4"))
	if !strings.Contains(buf.String(), "file migrate") || !strings.Contains(buf.String(), "target_dc=4") {
		t.Fatalf("expected file migrate error log, got %q", buf.String())
	}
}

func TestDownloadProgressTrackerConcurrentAndCompletionLog(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	const total = int64(12 * 512 * 1024)
	var lastSeen atomic.Int64
	tr := newDownloadProgressTracker("sample.bin", 4, total, func(cur, tot int64) {
		if tot != total {
			t.Errorf("total = %d; want %d", tot, total)
		}
		for {
			prevVal := lastSeen.Load()
			if cur < prevVal {
				t.Errorf("progress regressed: cur=%d < prev=%d", cur, prevVal)
				return
			}
			if lastSeen.CompareAndSwap(prevVal, cur) {
				return
			}
		}
	})
	tr.start = time.Now().Add(-2 * time.Second)

	var wg sync.WaitGroup
	for i := 12; i >= 1; i-- {
		wg.Add(1)
		go func(part int) {
			defer wg.Done()
			tr.Update(int64(part)*512*1024, total)
		}(i)
	}
	wg.Wait()

	if tr.maxDownloaded.Load() != total || lastSeen.Load() != total {
		t.Fatalf("max=%d lastSeen=%d; want %d", tr.maxDownloaded.Load(), lastSeen.Load(), total)
	}
	logs := buf.String()
	if got := strings.Count(logs, "telegram download completed"); got != 1 {
		t.Fatalf("expected exactly 1 completion log, got %d in %q", got, logs)
	}
	for _, field := range []string{"bytes=", "elapsed_ms=", "avg_mib_s=", "dc=4"} {
		if !strings.Contains(logs, field) {
			t.Fatalf("expected %q in completion log, got %q", field, logs)
		}
	}

	var seqLast int64
	seq := newDownloadProgressTracker("seq.bin", 2, 1000, func(cur, _ int64) {
		seqLast = cur
	})
	seq.Update(200, 1000)
	seq.Update(100, 1000)
	if seqLast != 200 {
		t.Fatalf("sequential regression: seqLast = %d; want 200", seqLast)
	}

	buf.Reset()
	thr := newDownloadProgressTracker("throttled.bin", 2, 1000, nil)
	thr.lastLogNano.Store(time.Now().Add(-downloadProgressLogInterval - time.Second).UnixNano())
	thr.Update(300, 1000)
	thr.Update(400, 1000)
	if got := strings.Count(buf.String(), "telegram download progress"); got != 1 {
		t.Fatalf("expected 1 throttled progress log, got %d in %q", got, buf.String())
	}

	buf.Reset()
	unknown := newDownloadProgressTracker("unknown.bin", 2, 0, nil)
	unknown.start = time.Now().Add(-time.Second)
	unknown.Update(512, 0)
	if strings.Contains(buf.String(), "telegram download completed") {
		t.Fatalf("unexpected early completion log for unknown size: %q", buf.String())
	}
	unknown.Complete(512)
	unknown.Complete(512)
	if got := strings.Count(buf.String(), "telegram download completed"); got != 1 {
		t.Fatalf("expected exactly 1 completion log after Complete calls, got %d in %q", got, buf.String())
	}
}

func TestUploadProgressTrackerConcurrentAndCompletionLog(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	const total = int64(12 * 512 * 1024)
	var lastSeen atomic.Int64
	tr := newUploadProgressTracker("sample.bin", total, func(cur, tot int64) {
		if tot != total {
			t.Errorf("total = %d; want %d", tot, total)
		}
		for {
			prevVal := lastSeen.Load()
			if cur < prevVal {
				t.Errorf("progress regressed: cur=%d < prev=%d", cur, prevVal)
				return
			}
			if lastSeen.CompareAndSwap(prevVal, cur) {
				return
			}
		}
	})
	tr.start = time.Now().Add(-2 * time.Second)

	var wg sync.WaitGroup
	for i := 12; i >= 1; i-- {
		wg.Add(1)
		go func(part int) {
			defer wg.Done()
			_ = tr.Chunk(context.Background(), uploader.ProgressState{
				Uploaded: int64(part) * 512 * 1024,
				Total:    total,
			})
		}(i)
	}
	wg.Wait()

	if lastSeen.Load() != total {
		t.Fatalf("lastSeen = %d; want %d", lastSeen.Load(), total)
	}
	logs := buf.String()
	if got := strings.Count(logs, "telegram upload completed"); got != 1 {
		t.Fatalf("expected exactly 1 completion log, got %d in %q", got, logs)
	}
	if !strings.Contains(logs, "avg_mib_s=") || !strings.Contains(logs, "elapsed_ms=") {
		t.Fatalf("expected throughput fields in completion log, got %q", logs)
	}

	if got := mibPerSec(2*1024*1024, 2*time.Second); got != 1 {
		t.Fatalf("mibPerSec = %v; want 1", got)
	}
	if got := mibPerSec(0, time.Second); got != 0 {
		t.Fatalf("mibPerSec(0) = %v; want 0", got)
	}
	if got := mibPerSec(1024, 0); got != 0 {
		t.Fatalf("mibPerSec(elapsed=0) = %v; want 0", got)
	}
}

type recordingUploaderRPC struct {
	mu          sync.Mutex
	bigParts    int
	maxPartSize int
}

func (r *recordingUploaderRPC) UploadSaveFilePart(_ context.Context, _ *tg.UploadSaveFilePartRequest) (bool, error) {
	return true, nil
}

func (r *recordingUploaderRPC) UploadSaveBigFilePart(_ context.Context, req *tg.UploadSaveBigFilePartRequest) (bool, error) {
	r.mu.Lock()
	r.bigParts++
	if len(req.Bytes) > r.maxPartSize {
		r.maxPartSize = len(req.Bytes)
	}
	r.mu.Unlock()
	return true, nil
}

func TestPooledUploaderFromPathStreams512KiBParts(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "big.bin")
	const fileSize = 11 * 1024 * 1024
	f, err := os.Create(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(fileSize); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var completedBytes atomic.Int64
	tr := newUploadProgressTracker("big.bin", fileSize, func(cur, tot int64) {
		if cur == tot {
			completedBytes.Store(cur)
		}
	})
	rpc := &recordingUploaderRPC{}
	up := uploader.NewUploader(rpc).
		WithPartSize(uploadPartSize).
		WithThreads(defaultUploadThreads).
		WithProgress(tr)

	if _, err := up.FromPath(context.Background(), tmp); err != nil {
		t.Fatalf("FromPath: %v", err)
	}
	if rpc.bigParts != fileSize/uploadPartSize {
		t.Fatalf("bigParts = %d; want %d", rpc.bigParts, fileSize/uploadPartSize)
	}
	if rpc.maxPartSize != uploadPartSize {
		t.Fatalf("maxPartSize = %d; want %d", rpc.maxPartSize, uploadPartSize)
	}
	if completedBytes.Load() != fileSize {
		t.Fatalf("completedBytes = %d; want %d", completedBytes.Load(), fileSize)
	}
}

func patternByte(offset int64) byte {
	return byte((offset*31 + 17) % 251)
}

type recordingDownloaderRPC struct {
	size        int64
	barrierOn   bool
	arrived     atomic.Int64
	gate        chan struct{}
	inFlight    atomic.Int64
	maxInFlight atomic.Int64

	mu       sync.Mutex
	parts    int
	maxLimit int
}

func (r *recordingDownloaderRPC) UploadGetFile(ctx context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	cur := r.inFlight.Add(1)
	for {
		prev := r.maxInFlight.Load()
		if cur <= prev || r.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer r.inFlight.Add(-1)

	if r.barrierOn {
		if r.arrived.Add(1) == 2 {
			close(r.gate)
		}
		select {
		case <-r.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	r.mu.Lock()
	r.parts++
	if req.Limit > r.maxLimit {
		r.maxLimit = req.Limit
	}
	r.mu.Unlock()

	if req.Offset >= r.size {
		return &tg.UploadFile{Type: &tg.StorageFileUnknown{}}, nil
	}
	length := int64(req.Limit)
	if req.Offset+length > r.size {
		length = r.size - req.Offset
	}
	data := make([]byte, length)
	for i := range data {
		data[i] = patternByte(req.Offset + int64(i))
	}
	return &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: data}, nil
}

func (r *recordingDownloaderRPC) UploadGetFileHashes(_ context.Context, _ *tg.UploadGetFileHashesRequest) ([]tg.FileHash, error) {
	return nil, nil
}

func (r *recordingDownloaderRPC) UploadReuploadCDNFile(_ context.Context, _ *tg.UploadReuploadCDNFileRequest) ([]tg.FileHash, error) {
	return nil, nil
}

func (r *recordingDownloaderRPC) UploadGetCDNFileHashes(_ context.Context, _ *tg.UploadGetCDNFileHashesRequest) ([]tg.FileHash, error) {
	return nil, nil
}

func (r *recordingDownloaderRPC) UploadGetWebFile(_ context.Context, _ *tg.UploadGetWebFileRequest) (*tg.UploadWebFile, error) {
	return nil, nil
}

func verifyPatternFile(t *testing.T, path string, wantSize int64) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if st.Size() != wantSize {
		t.Fatalf("file size = %d; want %d", st.Size(), wantSize)
	}

	buf := make([]byte, downloadPartSize)
	var offset int64
	for {
		n, rerr := f.Read(buf)
		for i := 0; i < n; i++ {
			want := patternByte(offset + int64(i))
			if buf[i] != want {
				t.Fatalf("byte mismatch at offset %d: got %d want %d", offset+int64(i), buf[i], want)
			}
		}
		offset += int64(n)
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("read %s: %v", path, rerr)
		}
	}
	if offset != wantSize {
		t.Fatalf("read bytes = %d; want %d", offset, wantSize)
	}
}

func TestParallelDownloaderToPathStreams512KiBParts(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	const fileSize = int64(11 * 1024 * 1024)
	dst := filepath.Join(t.TempDir(), "parallel.bin")
	rpc := &recordingDownloaderRPC{
		size:      fileSize,
		barrierOn: true,
		gate:      make(chan struct{}),
	}
	tr := newDownloadProgressTracker("parallel.bin", 2, fileSize, nil)
	sched := downloader.NewScheduler(downloader.SchedulerOptions{Start: downloadSchedulerStart, Max: defaultMaxInFlightDownloadChunks})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := downloader.NewDownloader().
		WithPartSize(downloadPartSize).
		WithAllowCDN(true).
		Download(rpc, &tg.InputDocumentFileLocation{ID: 1}).
		WithThreads(defaultDownloadThreads).
		WithSize(fileSize).
		WithScheduler(sched).
		WithProgress(tr.Update).
		ToPath(ctx, dst)
	if err != nil {
		t.Fatalf("ToPath: %v", err)
	}

	if rpc.parts != int(fileSize/downloadPartSize) {
		t.Fatalf("parts = %d; want %d", rpc.parts, fileSize/downloadPartSize)
	}
	if rpc.maxLimit != downloadPartSize {
		t.Fatalf("maxLimit = %d; want %d", rpc.maxLimit, downloadPartSize)
	}
	if rpc.maxInFlight.Load() < 2 {
		t.Fatalf("maxInFlight = %d; want >= 2", rpc.maxInFlight.Load())
	}
	verifyPatternFile(t, dst, fileSize)

	logs := buf.String()
	if got := strings.Count(logs, "telegram download completed"); got != 1 {
		t.Fatalf("expected exactly 1 completion log, got %d in %q", got, logs)
	}
	if !strings.Contains(logs, "avg_mib_s=") || !strings.Contains(logs, "elapsed_ms=") {
		t.Fatalf("expected throughput fields in completion log, got %q", logs)
	}
}

type fakeGetFileInvoker struct {
	data []byte
}

func (f fakeGetFileInvoker) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	req, ok := input.(*tg.UploadGetFileRequest)
	if !ok {
		return fmt.Errorf("unexpected request %T", input)
	}
	box, ok := output.(*tg.UploadFileBox)
	if !ok {
		return fmt.Errorf("unexpected output %T", output)
	}
	if req.Offset >= int64(len(f.data)) {
		box.File = &tg.UploadFile{Type: &tg.StorageFileUnknown{}}
		return nil
	}
	end := req.Offset + int64(req.Limit)
	if end > int64(len(f.data)) {
		end = int64(len(f.data))
	}
	chunk := make([]byte, end-req.Offset)
	copy(chunk, f.data[req.Offset:end])
	box.File = &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: chunk}
	return nil
}

func TestDownloadNilClientFallbackAndPathSafety(t *testing.T) {
	const size = int64(700 * 1024)
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = patternByte(int64(i))
	}

	fidStr, err := fileid.EncodeFileID(fileid.FileID{
		Type:       fileid.Document,
		DC:         2,
		ID:         42,
		AccessHash: 99,
	})
	if err != nil {
		t.Fatalf("EncodeFileID: %v", err)
	}

	ready := make(chan struct{})
	close(ready)
	m := &MTProto{
		cfg:    normalizeMTProtoConfig(MTProtoConfig{DownloadThreads: 8}),
		rawAPI: tg.NewClient(fakeGetFileInvoker{data: payload}),
		ready:  ready,
	}

	destDir := t.TempDir()
	var finalCur, finalTot int64
	gotPath, err := m.Download(context.Background(), FileRef{
		FileID: fidStr,
		Name:   "../../evil/sample.bin",
		Size:   size,
	}, destDir, func(cur, tot int64) {
		finalCur = cur
		finalTot = tot
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if filepath.Dir(gotPath) != destDir {
		t.Fatalf("downloaded path %q escaped destDir %q", gotPath, destDir)
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".part") {
			t.Fatalf("leftover .part file found: %s", entry.Name())
		}
	}
	verifyPatternFile(t, gotPath, size)
	if finalCur != size || finalTot != size {
		t.Fatalf("progress = (%d, %d); want (%d, %d)", finalCur, finalTot, size, size)
	}
}
