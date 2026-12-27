package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"
)

//go:embed index.html
var indexHTML []byte

const (
	appVersion             = "1.0.0"
	defaultMetadataTimeout = 3600
	minMetadataTimeout     = 5
	maxMetadataTimeout     = 86400
)

var defaultTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
	"udp://exodus.desync.com:6969/announce",
	"udp://tracker.openbittorrent.com:6969/announce",
	"udp://open.demonii.com:1337/announce",
	"udp://tracker.dler.org:6969/announce",
	"udp://explodie.org:6969/announce",
	"udp://tracker.theoks.net:6969/announce",
	"udp://tracker.qu.ax:6969/announce",
	"udp://tracker.bittor.pw:1337/announce",
	"udp://tracker-udp.gbitt.info:80/announce",
	"https://tracker.tamersunion.org:443/announce",
	"https://tracker.moeblog.cn:443/announce",
	"http://tracker.dler.com:6969/announce",
}

type torrentEntry struct {
	id          int
	uri         string
	name        string
	t           *torrent.Torrent
	paused      bool
	errMsg      string
	timeoutSecs int
	cancelMeta  context.CancelFunc

	mu         sync.Mutex
	lastSample time.Time
	lastRead   int64
	lastWrite  int64
	dlSpeedBps uint64
	ulSpeedBps uint64
}

type appServer struct {
	client      *torrent.Client
	downloadDir string
	dlLimiter   *rate.Limiter
	ulLimiter   *rate.Limiter

	mu          sync.RWMutex
	entries     map[int]*torrentEntry
	nextID      atomic.Int64
	dlLimitBps  *uint32
	ulLimitBps  *uint32
	stopUpload  bool
}

type errorBody struct {
	Error string `json:"error"`
}

type infoResponse struct {
	DownloadDir string `json:"download_dir"`
	Version     string `json:"version"`
}

type limitsPayload struct {
	DownloadBps *uint32 `json:"download_bps"`
	UploadBps   *uint32 `json:"upload_bps"`
	StopUpload  bool    `json:"stop_upload"`
}

type magnetRequest struct {
	URI                 string `json:"uri"`
	MetadataTimeoutSecs *int   `json:"metadata_timeout_secs"`
}

type addedResponse struct {
	ID     *int   `json:"id"`
	Status string `json:"status"`
}

type torrentSummary struct {
	ID               int     `json:"id"`
	Name             string  `json:"name"`
	State            string  `json:"state"`
	ProgressBytes    int64   `json:"progress_bytes"`
	TotalBytes       int64   `json:"total_bytes"`
	Finished         bool    `json:"finished"`
	DownloadSpeedBps uint64  `json:"download_speed_bps"`
	UploadSpeedBps   uint64  `json:"upload_speed_bps"`
	PeersLive        int     `json:"peers_live"`
	PeersSeeders     int     `json:"peers_seeders"`
	PeersConnecting  int     `json:"peers_connecting"`
	PeersSeen        int     `json:"peers_seen"`
	ETA              *string `json:"eta"`
	Error            *string `json:"error"`
}

func isSupportedTorrentURI(uri string) bool {
	if strings.HasPrefix(uri, "magnet:") ||
		strings.HasPrefix(uri, "http://") ||
		strings.HasPrefix(uri, "https://") {
		return true
	}
	if len(uri) != 40 {
		return false
	}
	for i := 0; i < len(uri); i++ {
		c := uri[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func extractMagnetName(uri string) string {
	if u, err := url.Parse(uri); err == nil {
		if dn := strings.TrimSpace(u.Query().Get("dn")); dn != "" {
			return dn
		}
	}
	if len(uri) > 64 {
		return uri[:64]
	}
	return uri
}

func clampTimeoutSecs(raw *int) int {
	if raw == nil {
		return defaultMetadataTimeout
	}
	v := *raw
	if v < minMetadataTimeout {
		return minMetadataTimeout
	}
	if v > maxMetadataTimeout {
		return maxMetadataTimeout
	}
	return v
}

func formatETA(remainingBytes int64, speedBps uint64) *string {
	if remainingBytes <= 0 || speedBps == 0 {
		return nil
	}
	secs := (remainingBytes + int64(speedBps) - 1) / int64(speedBps)
	h := secs / 3600
	m := (secs % 3600) / 60
	s := secs % 60
	var out string
	switch {
	case h > 0:
		out = fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		out = fmt.Sprintf("%dm %ds", m, s)
	default:
		out = fmt.Sprintf("%ds", s)
	}
	return &out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{Error: msg})
}

func newAppServer(downloadDir string, client *torrent.Client, dlLimiter, ulLimiter *rate.Limiter) *appServer {
	return &appServer{
		client:      client,
		downloadDir: downloadDir,
		dlLimiter:   dlLimiter,
		ulLimiter:   ulLimiter,
		entries:     make(map[int]*torrentEntry),
	}
}

func (s *appServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("GET /api/info", s.handleInfo)
	mux.HandleFunc("GET /api/limits", s.handleGetLimits)
	mux.HandleFunc("POST /api/limits", s.handleSetLimits)
	mux.HandleFunc("GET /api/torrents", s.handleList)
	mux.HandleFunc("POST /api/torrents/magnet", s.handleAddMagnet)
	mux.HandleFunc("POST /api/torrents/upload", s.handleUpload)
	mux.HandleFunc("POST /api/torrents/{id}/pause", s.handlePause)
	mux.HandleFunc("POST /api/torrents/{id}/resume", s.handleResume)
	mux.HandleFunc("POST /api/torrents/{id}/retry", s.handleRetry)
	mux.HandleFunc("POST /api/torrents/{id}/vlc", s.handleOpenVLC)
	mux.HandleFunc("DELETE /api/torrents/{id}", s.handleDelete)
	return mux
}

func (s *appServer) handleInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, infoResponse{
		DownloadDir: s.downloadDir,
		Version:     appVersion,
	})
}

func (s *appServer) handleGetLimits(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	resp := limitsPayload{DownloadBps: s.dlLimitBps, UploadBps: s.ulLimitBps, StopUpload: s.stopUpload}
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, resp)
}

func applyRateLimit(lim *rate.Limiter, bps *uint32) {
	if lim == nil {
		return
	}
	if bps == nil || *bps == 0 {
		lim.SetLimit(rate.Inf)
		lim.SetBurst(0)
		return
	}
	val := *bps
	lim.SetLimit(rate.Limit(val))
	burst := int(val)
	if burst < 64*1024 {
		burst = 64 * 1024
	}
	lim.SetBurst(burst)
}

func (s *appServer) handleSetLimits(w http.ResponseWriter, r *http.Request) {
	var payload limitsPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if payload.DownloadBps != nil && *payload.DownloadBps == 0 {
		payload.DownloadBps = nil
	}
	if payload.UploadBps != nil && *payload.UploadBps == 0 {
		payload.UploadBps = nil
	}

	applyRateLimit(s.dlLimiter, payload.DownloadBps)
	applyRateLimit(s.ulLimiter, payload.UploadBps)

	s.mu.Lock()
	s.dlLimitBps = payload.DownloadBps
	s.ulLimitBps = payload.UploadBps
	s.stopUpload = payload.StopUpload
	for _, entry := range s.entries {
		entry.mu.Lock()
		if entry.t != nil {
			if payload.StopUpload {
				entry.t.DisallowDataUpload()
			} else {
				entry.t.AllowDataUpload()
			}
		}
		entry.mu.Unlock()
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, payload)
}

func (s *appServer) handleList(w http.ResponseWriter, _ *http.Request) {
	now := time.Now()
	s.mu.RLock()
	snapshot := make([]*torrentEntry, 0, len(s.entries))
	for _, e := range s.entries {
		snapshot = append(snapshot, e)
	}
	s.mu.RUnlock()

	items := make([]torrentSummary, 0, len(snapshot))
	for _, entry := range snapshot {
		entry.mu.Lock()
		name := entry.name
		t := entry.t
		paused := entry.paused
		errMsg := entry.errMsg

		var (
			state            = "fetching metadata"
			progressBytes    int64
			totalBytes       int64
			finished         bool
			dlSpeed, ulSpeed uint64
			peersLive        int
			peersSeeders     int
			peersConnecting  int
			peersSeen        int
			eta              *string
		)

		if errMsg != "" {
			state = "error"
		} else if t != nil {
			stats := t.Stats()
			peersLive = stats.ActivePeers
			peersSeeders = stats.ConnectedSeeders
			peersConnecting = stats.HalfOpenPeers
			peersSeen = stats.TotalPeers

			readNow := stats.BytesReadData.Int64()
			writeNow := stats.BytesWrittenData.Int64()
			if !entry.lastSample.IsZero() {
				dt := now.Sub(entry.lastSample).Seconds()
				if dt >= 0.25 {
					if readNow >= entry.lastRead {
						entry.dlSpeedBps = uint64(float64(readNow-entry.lastRead) / dt)
					}
					if writeNow >= entry.lastWrite {
						entry.ulSpeedBps = uint64(float64(writeNow-entry.lastWrite) / dt)
					}
					entry.lastSample = now
					entry.lastRead = readNow
					entry.lastWrite = writeNow
				}
			} else {
				entry.lastSample = now
				entry.lastRead = readNow
				entry.lastWrite = writeNow
			}

			if t.Info() != nil {
				if infoName := t.Name(); infoName != "" {
					name = infoName
				}
				progressBytes = t.BytesCompleted()
				totalBytes = t.Length()
				finished = totalBytes > 0 && progressBytes >= totalBytes
				if paused {
					state = "paused"
				} else {
					state = "live"
					dlSpeed = entry.dlSpeedBps
					ulSpeed = entry.ulSpeedBps
					eta = formatETA(totalBytes-progressBytes, dlSpeed)
				}
			} else if paused {
				state = "paused"
			}
		}

		var errPtr *string
		if errMsg != "" {
			msg := errMsg
			errPtr = &msg
		}
		entry.mu.Unlock()

		items = append(items, torrentSummary{
			ID:               entry.id,
			Name:             name,
			State:            state,
			ProgressBytes:    progressBytes,
			TotalBytes:       totalBytes,
			Finished:         finished,
			DownloadSpeedBps: dlSpeed,
			UploadSpeedBps:   ulSpeed,
			PeersLive:        peersLive,
			PeersSeeders:     peersSeeders,
			PeersConnecting:  peersConnecting,
			PeersSeen:        peersSeen,
			ETA:              eta,
			Error:            errPtr,
		})
	}

	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	writeJSON(w, http.StatusOK, items)
}

func (s *appServer) handleAddMagnet(w http.ResponseWriter, r *http.Request) {
	var payload magnetRequest
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	uri := strings.TrimSpace(payload.URI)
	if uri == "" {
		writeError(w, http.StatusBadRequest, "magnet URI or URL cannot be empty")
		return
	}
	if !isSupportedTorrentURI(uri) {
		writeError(w, http.StatusBadRequest, "expected a magnet: link, http(s):// .torrent URL, or 40-char infohash")
		return
	}

	s.mu.Lock()
	for id, existing := range s.entries {
		existing.mu.Lock()
		same := existing.uri == uri
		hasErr := existing.errMsg != ""
		existing.mu.Unlock()
		if same && !hasErr {
			s.mu.Unlock()
			existingID := id
			writeJSON(w, http.StatusOK, addedResponse{ID: &existingID, Status: "already_queued"})
			return
		}
		if same && hasErr {
			delete(s.entries, id)
		}
	}

	id := int(s.nextID.Add(1))
	timeoutSecs := clampTimeoutSecs(payload.MetadataTimeoutSecs)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSecs)*time.Second)

	entry := &torrentEntry{
		id:          id,
		uri:         uri,
		name:        extractMagnetName(uri),
		timeoutSecs: timeoutSecs,
		cancelMeta:  cancel,
	}
	s.entries[id] = entry
	s.mu.Unlock()

	go s.resolveAndStart(entry, uri, timeoutSecs, ctx)

	writeJSON(w, http.StatusOK, addedResponse{ID: &id, Status: "queued"})
}

func (s *appServer) resolveAndStart(entry *torrentEntry, uri string, timeoutSecs int, ctx context.Context) {
	defer entry.cancelMeta()

	var (
		t   *torrent.Torrent
		err error
	)

	switch {
	case strings.HasPrefix(uri, "magnet:"):
		t, err = s.client.AddMagnet(uri)
	case len(uri) == 40:
		t, err = s.client.AddMagnet("magnet:?xt=urn:btih:" + uri)
	default:
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
		if reqErr != nil {
			err = reqErr
			break
		}
		resp, httpErr := http.DefaultClient.Do(req)
		if httpErr != nil {
			err = httpErr
			break
		}
		mi, parseErr := metainfo.Load(resp.Body)
		_ = resp.Body.Close()
		if parseErr != nil {
			err = parseErr
			break
		}
		t, err = s.client.AddTorrent(mi)
	}

	if err != nil {
		entry.mu.Lock()
		entry.errMsg = err.Error()
		entry.mu.Unlock()
		return
	}

	t.AddTrackers([][]string{defaultTrackers})

	entry.mu.Lock()
	entry.t = t
	entry.mu.Unlock()

	select {
	case <-t.GotInfo():
		s.mu.RLock()
		stopUl := s.stopUpload
		s.mu.RUnlock()
		if stopUl {
			t.DisallowDataUpload()
		}
		t.DownloadAll()
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Drop()
			entry.mu.Lock()
			entry.t = nil
			entry.errMsg = fmt.Sprintf("Metadata fetch timed out after %ds (no reachable peers)", timeoutSecs)
			entry.mu.Unlock()
		}
	}
}

func (s *appServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "failed to parse multipart upload")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing 'file' multipart field")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, 32<<20))
	if err != nil || len(data) == 0 {
		writeError(w, http.StatusBadRequest, "uploaded .torrent file is empty or unreadable")
		return
	}

	mi, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid .torrent file: %v", err))
		return
	}

	t, err := s.client.AddTorrent(mi)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	t.AddTrackers([][]string{defaultTrackers})
	<-t.GotInfo()
	t.DownloadAll()

	id := int(s.nextID.Add(1))
	name := t.Name()
	if name == "" {
		name = header.Filename
	}

	s.mu.Lock()
	s.entries[id] = &torrentEntry{
		id:   id,
		uri:  fmt.Sprintf("upload:%s:%d", header.Filename, id),
		name: name,
		t:    t,
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, addedResponse{ID: &id, Status: "added"})
}

func (s *appServer) lookupEntry(w http.ResponseWriter, r *http.Request) (*torrentEntry, bool) {
	idStr := r.PathValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid torrent id")
		return nil, false
	}
	s.mu.RLock()
	entry := s.entries[id]
	s.mu.RUnlock()
	if entry == nil {
		writeError(w, http.StatusNotFound, "torrent not found")
		return nil, false
	}
	return entry, true
}

func (s *appServer) handlePause(w http.ResponseWriter, r *http.Request) {
	entry, ok := s.lookupEntry(w, r)
	if !ok {
		return
	}
	entry.mu.Lock()
	if entry.t != nil {
		entry.t.DisallowDataDownload()
		entry.paused = true
	}
	entry.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *appServer) handleResume(w http.ResponseWriter, r *http.Request) {
	entry, ok := s.lookupEntry(w, r)
	if !ok {
		return
	}
	entry.mu.Lock()
	if entry.t != nil {
		entry.t.AllowDataDownload()
		entry.t.DownloadAll()
		entry.paused = false
	}
	entry.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *appServer) handleRetry(w http.ResponseWriter, r *http.Request) {
	entry, ok := s.lookupEntry(w, r)
	if !ok {
		return
	}
	entry.mu.Lock()
	entry.errMsg = ""
	if entry.t != nil && entry.t.Info() != nil {
		entry.t.AllowDataDownload()
		entry.t.DownloadAll()
		entry.paused = false
		entry.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if entry.cancelMeta != nil {
		entry.cancelMeta()
	}
	timeoutSecs := entry.timeoutSecs
	if timeoutSecs == 0 {
		timeoutSecs = defaultMetadataTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSecs)*time.Second)
	entry.cancelMeta = cancel
	uri := entry.uri
	entry.mu.Unlock()

	go s.resolveAndStart(entry, uri, timeoutSecs, ctx)
	w.WriteHeader(http.StatusNoContent)
}

func (s *appServer) handleOpenVLC(w http.ResponseWriter, r *http.Request) {
	entry, ok := s.lookupEntry(w, r)
	if !ok {
		return
	}
	entry.mu.Lock()
	t := entry.t
	entry.mu.Unlock()
	if t == nil || t.Info() == nil {
		writeError(w, http.StatusNotFound, "media file not ready yet")
		return
	}

	videoExts := map[string]bool{".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".webm": true, ".m4v": true, ".ts": true, ".flv": true}
	var bestVideo, bestAny string
	var bestVideoLen, bestAnyLen int64
	for _, f := range t.Files() {
		full := filepath.Join(s.downloadDir, f.Path())
		if _, err := os.Stat(full); err != nil {
			continue
		}
		ext := strings.ToLower(filepath.Ext(f.Path()))
		if videoExts[ext] && f.Length() > bestVideoLen {
			bestVideo = full
			bestVideoLen = f.Length()
		}
		if f.Length() > bestAnyLen {
			bestAny = full
			bestAnyLen = f.Length()
		}
	}
	chosen := bestVideo
	if chosen == "" {
		chosen = bestAny
	}
	if chosen == "" {
		writeError(w, http.StatusNotFound, "media file not created on disk yet")
		return
	}

	candidates := []string{
		`C:\Program Files\VideoLAN\VLC\vlc.exe`,
		`C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`,
	}
	var cmd *exec.Cmd
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			cmd = exec.Command(p, chosen)
			break
		}
	}
	if cmd == nil {
		cmd = exec.Command("cmd", "/C", "start", "", chosen)
	}
	if err := cmd.Start(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "launched", "path": chosen})
}

func (s *appServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid torrent id")
		return
	}

	s.mu.Lock()
	entry := s.entries[id]
	if entry != nil {
		delete(s.entries, id)
	}
	s.mu.Unlock()

	if entry == nil {
		writeError(w, http.StatusNotFound, "torrent not found")
		return
	}

	deleteFiles := r.URL.Query().Get("delete_files") == "true"

	entry.mu.Lock()
	if entry.cancelMeta != nil {
		entry.cancelMeta()
	}
	t := entry.t
	entry.mu.Unlock()

	if t != nil {
		var filesToDelete []string
		if deleteFiles && t.Info() != nil {
			for _, f := range t.Files() {
				filesToDelete = append(filesToDelete, filepath.Join(s.downloadDir, f.Path()))
			}
		}
		t.Drop()
		for _, p := range filesToDelete {
			_ = os.Remove(p)
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func main() {
	downloadDir := os.Getenv("TORRENT_DOWNLOAD_DIR")
	if downloadDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			downloadDir = filepath.Join(home, "Downloads")
		} else {
			downloadDir = "./downloads"
		}
	}
	absDir, err := filepath.Abs(downloadDir)
	if err != nil {
		log.Fatalf("resolve download dir: %v", err)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		log.Fatalf("create download dir: %v", err)
	}

	dlLimiter := rate.NewLimiter(rate.Inf, 0)
	ulLimiter := rate.NewLimiter(rate.Inf, 0)

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = absDir
	cfg.EstablishedConnsPerTorrent = 250
	cfg.HalfOpenConnsPerTorrent = 50
	cfg.DownloadRateLimiter = dlLimiter
	cfg.UploadRateLimiter = ulLimiter

	client, err := torrent.NewClient(cfg)
	if err != nil {
		log.Fatalf("create torrent client: %v", err)
	}
	defer client.Close()

	srvApp := newAppServer(absDir, client, dlLimiter, ulLimiter)
	port := os.Getenv("PORT")
	if port == "" {
		port = "3002"
	}

	httpServer := &http.Server{
		Addr:              "0.0.0.0:" + port,
		Handler:           srvApp.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		log.Println("Shutting down cleanly...")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	}()

	log.Printf("TorrentWeb (Go) v%s running at http://localhost:%s (downloads: %s)", appVersion, port, absDir)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server failed: %v", err)
	}
}
