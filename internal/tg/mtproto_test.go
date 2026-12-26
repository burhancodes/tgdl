package tg

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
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
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/telegram"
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
				secs, ok := IsFlood(got)
				if !ok || secs != tc.wantFlood {
					t.Fatalf("expected flood wait %d, got secs=%d ok=%v err=%v", tc.wantFlood, secs, ok, got)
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

func TestDownloadProgressWriter(t *testing.T) {
	var buf bytes.Buffer
	var current, total int64
	pw := &downloadProgressWriter{
		w:     &buf,
		total: 100,
		fn: func(c, tot int64) {
			current = c
			total = tot
		},
	}

	n, err := pw.Write([]byte("hello world"))
	if err != nil {
		t.Fatal(err)
	}
	if n != 11 {
		t.Fatalf("expected 11, got %d", n)
	}
	if current != 11 || total != 100 {
		t.Fatalf("expected current 11, total 100, got current=%d total=%d", current, total)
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
	if mDefault.cfg.UploadPoolSize != defaultUploadPoolSize {
		t.Fatalf("default UploadPoolSize = %d; want %d", mDefault.cfg.UploadPoolSize, defaultUploadPoolSize)
	}
	if mDefault.cfg.NoUpdates {
		t.Fatal("expected NoUpdates to default to false")
	}
	if mDefault.newUploader() == nil {
		t.Fatal("expected non-nil uploader")
	}

	mCustom := NewMTProto(MTProtoConfig{APIID: 1, APIHash: "hash", BotToken: "1:tok", UploadPoolSize: 16, NoUpdates: true}, nil)
	if mCustom.cfg.UploadPoolSize != 16 {
		t.Fatalf("custom UploadPoolSize = %d; want 16", mCustom.cfg.UploadPoolSize)
	}
	if !mCustom.cfg.NoUpdates {
		t.Fatal("expected NoUpdates to be true")
	}
	if mCustom.newUploader() == nil {
		t.Fatal("expected non-nil uploader for custom config")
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
	mw := floodLogMiddleware()
	invFlood := mw.Handle(stubInvoker{err: &codec.ProtocolErr{Code: codec.CodeTransportFlood}})
	_ = invFlood.Invoke(context.Background(), nil, nil)
	if !strings.Contains(buf.String(), "transport flood (-429)") {
		t.Fatalf("expected transport flood middleware log, got %q", buf.String())
	}

	buf.Reset()
	invWait := mw.Handle(stubInvoker{err: &tgerr.Error{Code: 420, Message: "FLOOD_WAIT_17"}})
	_ = invWait.Invoke(context.Background(), nil, nil)
	if !strings.Contains(buf.String(), "flood wait") || !strings.Contains(buf.String(), "retry_after_s=17") {
		t.Fatalf("expected flood wait middleware log with retry_after_s=17, got %q", buf.String())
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
		WithThreads(defaultUploadPoolSize).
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
