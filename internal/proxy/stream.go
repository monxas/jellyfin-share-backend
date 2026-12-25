package proxy

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/config"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/database"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/jellyfin"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/models"
)

type StreamProxy struct {
	db         *database.DB
	jf         *jellyfin.Client
	cfg        *config.Config
	httpClient *http.Client
}

func NewStreamProxy(db *database.DB, jf *jellyfin.Client, cfg *config.Config) *StreamProxy {
	return &StreamProxy{
		db:  db,
		jf:  jf,
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 0, // No timeout for streaming
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

func (p *StreamProxy) ServeStream(w http.ResponseWriter, r *http.Request) {
	sessionIDStr := chi.URLParam(r, "sessionId")
	sessionID, err := uuid.Parse(sessionIDStr)
	if err != nil {
		http.Error(w, "invalid session", http.StatusBadRequest)
		return
	}

	// Validate session
	session, err := p.db.GetSessionByID(r.Context(), sessionID)
	if err != nil || session == nil {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}

	if session.FinishedAt.Valid {
		http.Error(w, "session has ended", http.StatusForbidden)
		return
	}

	// Check if session is still active (heartbeat)
	if !session.IsActive(p.cfg.SessionHeartbeatTimeout) {
		p.db.FinishSession(r.Context(), sessionID, models.TerminationReasonTimeout)
		http.Error(w, "session timed out", http.StatusForbidden)
		return
	}

	// Get the share
	share, err := p.db.GetShareByID(r.Context(), session.ShareID)
	if err != nil || share == nil || !share.IsValid() {
		http.Error(w, "share not available", http.StatusForbidden)
		return
	}

	// Get the path after the session ID
	path := chi.URLParam(r, "*")
	if path == "" {
		path = "master.m3u8"
	}
	if !validStreamPath(path) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	// Determine which item to stream. This comes from the session, which pinned it at
	// play time after the share (and, for a season, the episode) was validated. It must
	// never come from the request: the viewer controls the query string, and taking an
	// item id from there turned every share link into a key to the whole library.
	itemID := share.JellyfinItemID
	if session.JellyfinItemID.Valid && session.JellyfinItemID.String != "" {
		itemID = session.JellyfinItemID.String
	}

	if !validItemID(itemID) {
		http.Error(w, "invalid item", http.StatusBadRequest)
		return
	}

	// Build Jellyfin URL
	jellyfinURL := p.buildJellyfinStreamURL(itemID, path, r.URL.RawQuery, session)

	// Proxy the request
	p.proxyRequest(w, r, jellyfinURL, strings.HasSuffix(path, ".m3u8"))
}

// The path and item ID are spliced into a Jellyfin URL that carries admin
// credentials, so only plain HLS/segment names and Jellyfin IDs are allowed:
// no "..", "?", "%" or "/"-prefixed segments that could reach other endpoints.
var (
	streamPathRe = regexp.MustCompile(`^[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*\.(m3u8|ts|m4s|mp4)$|^stream$`)
	itemIDRe     = regexp.MustCompile(`^[0-9a-fA-F]{32}$|^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func validStreamPath(path string) bool { return streamPathRe.MatchString(path) }

func validItemID(id string) bool { return itemIDRe.MatchString(id) }

func isHEVCCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "hevc", "h265":
		return true
	default:
		return false
	}
}

func (p *StreamProxy) buildJellyfinStreamURL(itemID, path, query string, session *models.ShareSession) string {
	baseURL := p.jf.BaseURL()

	// Auth goes in the Authorization header (set in proxyRequest). Everything that
	// decides what is served comes from the session; the viewer's query only keeps the
	// parameters Jellyfin itself writes into its playlists.
	params := filterPlaylistParams(query)
	params.Set("DeviceId", "jfshare-backend")
	params.Set("MediaSourceId", itemID)
	// Jellyfin embeds the caller's API key in the URLs of these optional playlists.
	params.Set("EnableTrickplay", "false")
	params.Set("EnableSubtitlesInManifest", "false")

	if session != nil {
		if session.AudioStreamIndex.Valid {
			params.Set("AudioStreamIndex", strconv.FormatInt(session.AudioStreamIndex.Int64, 10))
		}
		if session.SubtitleStreamIndex.Valid {
			params.Set("SubtitleStreamIndex", strconv.FormatInt(session.SubtitleStreamIndex.Int64, 10))
			// Burn subtitles into the video: HLS side-car tracks would need a second
			// proxied endpoint and would not survive the transcode.
			params.Set("SubtitleMethod", "Encode")
		}
	}

	// Handle different path types
	if strings.HasSuffix(path, ".m3u8") {
		// Apple's HLS specification requires fragmented MP4 (fMP4) for HEVC streams;
		// MPEG-TS causes audio-only black-screen playback on iOS/WebKit.
		if session != nil && session.VideoCodec.Valid && isHEVCCodec(session.VideoCodec.String) {
			params.Set("SegmentContainer", "mp4")
		}
		// HLS manifest
		if path == "master.m3u8" {
			return baseURL + "/Videos/" + itemID + "/master.m3u8?" + params.Encode()
		}
		// Sub-playlist
		return baseURL + "/Videos/" + itemID + "/" + path + "?" + params.Encode()
	}

	if strings.HasSuffix(path, ".ts") || strings.HasSuffix(path, ".m4s") || strings.HasSuffix(path, ".mp4") {
		// Segment file - remove AudioCodec param as it can confuse FFmpeg
		// (AudioCodec=m3u8 from manifest URLs is not a valid codec)
		params.Del("AudioCodec")
		return baseURL + "/Videos/" + itemID + "/" + path + "?" + params.Encode()
	}

	// Generic video stream
	params.Set("Static", "true")
	return baseURL + "/Videos/" + itemID + "/stream?" + params.Encode()
}

// playlistParams are the query parameters Jellyfin adds to the URLs in its HLS
// playlists, keyed by lower-case name because Jellyfin matches them case-insensitively.
// PlaySessionId is left out on purpose: it makes Jellyfin serve the media of whichever
// transcode has that id instead of MediaSourceId.
var playlistParams = map[string]string{
	"runtimeticks":             "runtimeTicks",
	"actualsegmentlengthticks": "actualSegmentLengthTicks",
	"videocodec":               "VideoCodec",
	"audiocodec":               "AudioCodec",
	"videobitrate":             "VideoBitrate",
	"segmentcontainer":         "SegmentContainer",
	"transcodereasons":         "TranscodeReasons",
	"allowvideostreamcopy":     "AllowVideoStreamCopy",
	"h264-profile":             "h264-profile",
	"hevc-profile":             "hevc-profile",
	"av1-profile":              "av1-profile",
}

func filterPlaylistParams(query string) url.Values {
	in, _ := url.ParseQuery(query)
	out := url.Values{}
	for name, values := range in {
		if canonical, ok := playlistParams[strings.ToLower(name)]; ok && len(values) > 0 {
			out.Set(canonical, values[0])
		}
	}
	return out
}

const maxPlaylistBytes = 16 << 20

var apiKeyParamRe = regexp.MustCompile(`(?i)(api_?key=)[^&"'\s]*`)

// redactPlaylist removes credentials from a playlist before it reaches a viewer.
func redactPlaylist(body []byte, apiKey string) []byte {
	body = apiKeyParamRe.ReplaceAll(body, []byte("$1"))
	if apiKey != "" {
		body = bytes.ReplaceAll(body, []byte(apiKey), nil)
	}
	return body
}

func (p *StreamProxy) proxyRequest(w http.ResponseWriter, r *http.Request, targetURL string, playlist bool) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, nil)
	if err != nil {
		log.Printf("Failed to create proxy request: %v", err)
		http.Error(w, "proxy error", http.StatusBadGateway)
		return
	}
	req.Header.Set("Authorization", p.jf.AuthHeader())

	// Copy relevant headers
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" && !playlist {
		req.Header.Set("Range", rangeHeader)
	}
	if acceptHeader := r.Header.Get("Accept"); acceptHeader != "" {
		req.Header.Set("Accept", acceptHeader)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		log.Printf("Failed to proxy request to Jellyfin: %v", err)
		http.Error(w, "proxy error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	var body io.Reader = resp.Body
	if playlist {
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1))
		if err != nil || len(data) > maxPlaylistBytes {
			log.Printf("Failed to read playlist from Jellyfin: %d bytes, %v", len(data), err)
			http.Error(w, "proxy error", http.StatusBadGateway)
			return
		}
		data = redactPlaylist(data, p.jf.APIKey())
		body = bytes.NewReader(data)
		resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
	}

	// Copy response headers
	for key, values := range resp.Header {
		// Skip hop-by-hop headers
		if isHopByHopHeader(key) {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	// Set cache control for streaming content
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	w.WriteHeader(resp.StatusCode)

	// Stream the response
	io.Copy(w, body)
}

func isHopByHopHeader(header string) bool {
	hopByHopHeaders := map[string]bool{
		"Connection":          true,
		"Keep-Alive":          true,
		"Proxy-Authenticate":  true,
		"Proxy-Authorization": true,
		"Te":                  true,
		"Trailers":            true,
		"Transfer-Encoding":   true,
		"Upgrade":             true,
	}
	return hopByHopHeaders[header]
}

// ServeImage proxies images from Jellyfin
func (p *StreamProxy) ServeImage(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	imageType := chi.URLParam(r, "type")

	share, err := p.db.GetShareByToken(r.Context(), token)
	if err != nil || share == nil || !share.IsValid() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	var imageURL string
	switch imageType {
	case "poster":
		imageURL = p.jf.GetPosterURL(share.JellyfinItemID)
	case "backdrop":
		imageURL = p.jf.GetBackdropURL(share.JellyfinItemID)
	case "logo":
		imageURL = p.jf.GetLogoURL(share.JellyfinItemID)
	case "thumb":
		imageURL = p.jf.GetThumbURL(share.JellyfinItemID)
	default:
		http.Error(w, "invalid image type", http.StatusBadRequest)
		return
	}

	// Add query params for sizing
	sizing := url.Values{}
	if maxWidth := r.URL.Query().Get("maxWidth"); maxWidth != "" {
		sizing.Set("maxWidth", maxWidth)
	}
	if maxHeight := r.URL.Query().Get("maxHeight"); maxHeight != "" {
		sizing.Set("maxHeight", maxHeight)
	}
	if quality := r.URL.Query().Get("quality"); quality != "" {
		sizing.Set("quality", quality)
	}
	if len(sizing) > 0 {
		imageURL += "?" + sizing.Encode()
	}

	// Proxy with caching enabled
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, imageURL, nil)
	if err != nil {
		http.Error(w, "error", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Authorization", p.jf.AuthHeader())

	resp, err := p.httpClient.Do(req)
	if err != nil {
		http.Error(w, "error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Copy headers
	for key, values := range resp.Header {
		if isHopByHopHeader(key) {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	// Enable caching for images
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}
