package jobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/burhanverse/tgdl/internal/config"
	"github.com/burhanverse/tgdl/internal/dl"
	"github.com/burhanverse/tgdl/internal/store"
)

func TestClassifyURL(t *testing.T) {
	cfg := &config.Config{GofileBypassHost: "gf.1drv.eu.org"}
	cases := []struct {
		url  string
		want URLClass
	}{
		{"https://drive.google.com/file/d/abc123/view", ClassDrive},
		{"https://docs.google.com/document/d/abc123/edit", ClassDrive},
		{"gdrive:https://drive.google.com/drive/folders/xyz", ClassDrive},
		{"gd2tg:123456", ClassDrive},
		{"https://mega.nz/file/ABC#key", ClassMega},
		{"https://mega.co.nz/#F!ABC!key", ClassMega},
		{"mega:https://mega.nz/folder/ABC#key", ClassMega},
		{"https://gofile.io/d/QGjyK2", ClassGofile},
		{"https://gf.1drv.eu.org/QGjyK2", ClassGofile},
		{"gofile:QGjyK2", ClassGofile},
		{"gf:https://gofile.io/d/QGjyK2", ClassGofile},
		{"magnet:?xt=urn:btih:123456", ClassTorrent},
		{"https://example.com/linux.torrent", ClassTorrent},
		{"https://example.com/linux.torrent?token=1", ClassTorrent},
		{"torrent:/tmp/test.torrent", ClassTorrent},
		{"metalink:/tmp/test.metalink", ClassTorrent},
		{"https://example.com/files.meta4", ClassTorrent},
		{"ftp://ftp.example.com/archive.tar.gz", ClassTorrent},
		{"https://example.com/video.mp4", ClassDirect},
		{"https://example.com/stream.m3u8?auth=1", ClassDirect},
		{"direct:https://example.com/custom", ClassDirect},
		{"https://pixiv.net/artworks/12345", ClassWeb},
		{"https://twitter.com/user/status/1", ClassWeb},
		{"cdl:https://cyberdrop.me/a/123", ClassWeb},
		{"cyberdrop-dl:https://bunkr.si/a/123", ClassWeb},
	}

	for _, tc := range cases {
		if got := ClassifyURL(cfg, tc.url); got != tc.want {
			t.Errorf("ClassifyURL(%q) = %q, want %q", tc.url, got, tc.want)
		}
		if got := ClassifyURL(nil, tc.url); tc.url != "https://gf.1drv.eu.org/QGjyK2" && got != tc.want {
			t.Errorf("ClassifyURL(nil, %q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

func TestSmartSource_Match(t *testing.T) {
	s := newSmartSource(&Deps{Cfg: &config.Config{}}, nil)

	mixed, _ := json.Marshal([]string{"https://mega.nz/file/1#k", "https://example.com/a.mp4"})
	same, _ := json.Marshal([]string{"https://example.com/1.mp4", "https://example.com/2.mp4"})

	cases := []struct {
		name string
		req  *Request
		want bool
	}{
		{
			name: "single_url",
			req:  &Request{Job: &store.Job{URL: "https://example.com/1.mp4"}, URL: "https://example.com/1.mp4"},
			want: false,
		},
		{
			name: "homogeneous_list",
			req:  &Request{Job: &store.Job{URL: string(same)}, URL: "https://example.com/1.mp4"},
			want: false,
		},
		{
			name: "forced_engine",
			req:  &Request{Job: &store.Job{URL: string(mixed)}, Args: dl.Args{Engine: "direct"}},
			want: false,
		},
		{
			name: "mixed_list",
			req:  &Request{Job: &store.Job{URL: string(mixed)}, URL: "https://mega.nz/file/1#k"},
			want: true,
		},
	}

	for _, tc := range cases {
		if got := s.Match(tc.req); got != tc.want {
			t.Errorf("%s: Match = %v, want %v", tc.name, got, tc.want)
		}
	}
}

type fakeSmartSubSource struct {
	name      string
	match     func(*Request) bool
	monitored bool
	calls     *[]string
	failOn    string
	onFetch   func(*Request)
}

func (f *fakeSmartSubSource) Name() string        { return f.name }
func (f *fakeSmartSubSource) DiskMonitored() bool { return f.monitored }
func (f *fakeSmartSubSource) Match(r *Request) bool {
	if f.match != nil {
		return f.match(r)
	}
	return true
}
func (f *fakeSmartSubSource) Fetch(_ context.Context, r *Request) dl.Result {
	if f.calls != nil {
		*f.calls = append(*f.calls, f.name+":"+filepath.Base(r.Dest)+":"+r.Job.URL)
	}
	if f.onFetch != nil {
		f.onFetch(r)
	}
	if f.failOn != "" && strings.Contains(r.Job.URL, f.failOn) {
		return dl.Result{ErrorTail: "simulated failure"}
	}
	p := filepath.Join(r.Dest, "out.bin")
	if err := os.WriteFile(p, []byte("ok"), 0o644); err != nil {
		return dl.Result{ErrorTail: err.Error()}
	}
	return dl.Result{OK: true, Files: []string{p}}
}

func TestSmartSource_GroupingAndOrder(t *testing.T) {
	urls := []string{
		"https://example.com/1.mp4",
		"https://example.com/2.mp4",
		"https://pixiv.net/artworks/1",
		"https://pixiv.net/artworks/2",
		"https://mega.nz/file/A#k",
		"https://mega.nz/file/B#k",
		"magnet:?xt=urn:btih:111",
		"magnet:?xt=urn:btih:222",
	}
	raw, _ := json.Marshal(urls)
	dest := t.TempDir()
	st := newState(&store.Job{ID: "smart1", URL: string(raw)}, dest, dest+"_extract", context.Background())

	var calls []string
	inner := []Source{
		&fakeSmartSubSource{name: "mega", match: func(r *Request) bool { return strings.Contains(r.URL, "mega.nz") }, calls: &calls},
		&fakeSmartSubSource{name: "aria2", match: func(r *Request) bool { return isAriaTarget(r.URL) }, calls: &calls},
		&fakeSmartSubSource{name: "direct", match: func(r *Request) bool { return dl.IsDirectURL(r.URL) }, calls: &calls},
		&fakeSmartSubSource{name: "gallery-dl", monitored: true, calls: &calls},
	}

	src := newSmartSource(&Deps{Cfg: &config.Config{DataDir: t.TempDir()}}, inner)
	if !src.Match(&Request{Job: st.Job(), URL: urls[0]}) {
		t.Fatal("expected smartSource to match mixed list")
	}
	res := src.Fetch(context.Background(), &Request{Job: st.Job(), URL: urls[0], Dest: dest, St: st})
	if !res.OK {
		t.Fatalf("expected OK, got %+v", res)
	}

	want := []string{
		`direct:g01:["https://example.com/1.mp4","https://example.com/2.mp4"]`,
		`gallery-dl:g02:https://pixiv.net/artworks/1`,
		`gallery-dl:g03:https://pixiv.net/artworks/2`,
		`mega:g04:["https://mega.nz/file/A#k","https://mega.nz/file/B#k"]`,
		`aria2:g05:magnet:?xt=urn:btih:111`,
		`aria2:g06:magnet:?xt=urn:btih:222`,
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls =\n%v\nwant:\n%v", calls, want)
	}
	if len(res.Files) != 6 {
		t.Fatalf("expected 6 files across 6 group subdirs, got %d", len(res.Files))
	}
}

func TestSmartSource_FailedGroupContinuesAndAllFail(t *testing.T) {
	urls := []string{"https://example.com/bad.mp4", "https://mega.nz/file/good#k"}
	raw, _ := json.Marshal(urls)
	dest := t.TempDir()
	st := newState(&store.Job{ID: "smart2", URL: string(raw)}, dest, dest+"_extract", context.Background())

	inner := []Source{
		&fakeSmartSubSource{name: "mega", match: func(r *Request) bool { return strings.Contains(r.URL, "mega.nz") }},
		&fakeSmartSubSource{name: "direct", match: func(r *Request) bool { return dl.IsDirectURL(r.URL) }, failOn: "bad.mp4"},
	}

	src := newSmartSource(&Deps{Cfg: &config.Config{}}, inner)
	res := src.Fetch(context.Background(), &Request{Job: st.Job(), URL: urls[0], Dest: dest, St: st})
	if !res.OK {
		t.Fatalf("expected partial success when second group succeeds, got %+v", res)
	}
	skips := st.skips()
	if len(skips) != 1 || skips[0].Name != "https://example.com/bad.mp4" {
		t.Fatalf("expected 1 skip for bad.mp4, got %+v", skips)
	}

	dest2 := t.TempDir()
	st2 := newState(&store.Job{ID: "smart3", URL: string(raw)}, dest2, dest2+"_extract", context.Background())
	innerFail := []Source{
		&fakeSmartSubSource{name: "mega", match: func(r *Request) bool { return strings.Contains(r.URL, "mega.nz") }, failOn: "good"},
		&fakeSmartSubSource{name: "direct", match: func(r *Request) bool { return dl.IsDirectURL(r.URL) }, failOn: "bad.mp4"},
	}
	srcFail := newSmartSource(&Deps{Cfg: &config.Config{}}, innerFail)
	res2 := srcFail.Fetch(context.Background(), &Request{Job: st2.Job(), URL: urls[0], Dest: dest2, St: st2})
	if res2.OK {
		t.Fatalf("expected OK=false when all groups fail")
	}
}

func TestSmartSource_ContextCancelBetweenGroups(t *testing.T) {
	urls := []string{"https://example.com/1.mp4", "https://mega.nz/file/2#k"}
	raw, _ := json.Marshal(urls)
	dest := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	st := newState(&store.Job{ID: "smart4", URL: string(raw)}, dest, dest+"_extract", ctx)

	var calls []string
	inner := []Source{
		&fakeSmartSubSource{name: "mega", match: func(r *Request) bool { return strings.Contains(r.URL, "mega.nz") }, calls: &calls},
		&fakeSmartSubSource{name: "direct", calls: &calls, onFetch: func(_ *Request) { cancel() }},
	}

	src := newSmartSource(&Deps{Cfg: &config.Config{}}, inner)
	res := src.Fetch(ctx, &Request{Job: st.Job(), URL: urls[0], Dest: dest, St: st})
	if res.OK {
		t.Fatalf("expected OK=false on cancelled context")
	}
	if len(calls) != 1 {
		t.Fatalf("expected only 1 group to run before cancel, got %v", calls)
	}
}
