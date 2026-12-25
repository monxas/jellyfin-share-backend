package proxy

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/jellyfin-share/jellyfin-share-backend/internal/jellyfin"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/models"
)

const testItem = "0123456789abcdef0123456789abcdef"

func TestStreamURLIgnoresViewerSelection(t *testing.T) {
	p := &StreamProxy{jf: jellyfin.NewClient("http://jf", "secret")}
	query := "MEDIASOURCEID=other&subtitleMethod=Hls&enableTrickplay=true&ENABLESUBTITLESINMANIFEST=true" +
		"&api_key=x&ApiKey=x&audiostreamindex=9&params=x&PlaySessionId=x&RUNTIMETICKS=5&hevc-profile=main"
	for _, path := range []string{"master.m3u8", "main.m3u8", "hls1/main/0.ts", "stream"} {
		u, err := url.Parse(p.buildJellyfinStreamURL(testItem, path, query, nil))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for name, values := range u.Query() {
			key := strings.ToLower(name)
			if _, dup := got[key]; dup || len(values) != 1 {
				t.Errorf("%s: ambiguous parameter %q", path, name)
			}
			got[key] = values[0]
		}
		want := map[string]string{"mediasourceid": testItem, "enabletrickplay": "false",
			"enablesubtitlesinmanifest": "false", "runtimeticks": "5", "hevc-profile": "main"}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: %s = %q, want %q", path, k, got[k], v)
			}
		}
		for _, k := range []string{"subtitlemethod", "api_key", "apikey", "audiostreamindex", "params", "playsessionid"} {
			if _, ok := got[k]; ok {
				t.Errorf("%s: viewer parameter %s was forwarded", path, k)
			}
		}
	}
}

func TestPlaylistCredentialsAreRedacted(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-IMAGE-STREAM-INF:URI=\"Trickplay/320/tiles.m3u8?MediaSourceId=a&ApiKey=secret\"\n" +
		"x.m3u8?api_key=other&a=b\nplain-secret\nmain.m3u8?VideoCodec=h264\n"
	jf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "secret") || r.Header.Get("Range") != "" {
			t.Errorf("unexpected upstream headers: %v", r.Header)
		}
		io.WriteString(w, playlist)
	}))
	defer jf.Close()
	p := NewStreamProxy(nil, jellyfin.NewClient(jf.URL, "secret"), nil)

	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Range", "bytes=0-10")
	w := httptest.NewRecorder()
	p.proxyRequest(w, r, jf.URL, true)

	body := w.Body.String()
	if strings.Contains(body, "secret") || strings.Contains(body, "other") {
		t.Errorf("credential reached the viewer:\n%s", body)
	}
	if !strings.Contains(body, "main.m3u8?VideoCodec=h264") || !strings.Contains(body, "api_key=&a=b") {
		t.Errorf("playlist damaged:\n%s", body)
	}
	if got := w.Header().Get("Content-Length"); got != "" && got != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length %s for %d bytes", got, len(body))
	}
}

func TestHEVCSessionSetsSegmentContainerMP4OnPlaylist(t *testing.T) {
	p := &StreamProxy{jf: jellyfin.NewClient("http://jf", "secret")}

	for _, codec := range []string{"hevc", "HEVC", "h265"} {
		sess := &models.ShareSession{VideoCodec: sql.NullString{String: codec, Valid: true}}
		for _, path := range []string{"master.m3u8", "main.m3u8"} {
			u, err := url.Parse(p.buildJellyfinStreamURL(testItem, path, "", sess))
			if err != nil {
				t.Fatal(err)
			}
			if got := u.Query().Get("SegmentContainer"); got != "mp4" {
				t.Errorf("codec=%s path=%s: SegmentContainer = %q, want %q", codec, path, got, "mp4")
			}
		}
		// Segment URLs should not have SegmentContainer injected unilaterally
		u, err := url.Parse(p.buildJellyfinStreamURL(testItem, "hls1/main/0.ts", "", sess))
		if err != nil {
			t.Fatal(err)
		}
		if got := u.Query().Get("SegmentContainer"); got != "" {
			t.Errorf("codec=%s segment: SegmentContainer = %q, want empty", codec, got)
		}
	}

	// Non-HEVC sessions should not force SegmentContainer=mp4
	h264 := &models.ShareSession{VideoCodec: sql.NullString{String: "h264", Valid: true}}
	u, err := url.Parse(p.buildJellyfinStreamURL(testItem, "master.m3u8", "", h264))
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("SegmentContainer"); got != "" {
		t.Errorf("h264 master.m3u8: SegmentContainer = %q, want empty", got)
	}
}
