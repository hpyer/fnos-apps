package clash

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const dayMs int64 = 86400000

var (
	logLevelRank  = map[string]int{"debug": 0, "info": 1, "warning": 2, "error": 3}
	isoLineRe     = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z)\s`)
	logLineParse  = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z)\s+\[(debug|info|warning|error)\]\s+([^:\s]+):\s?(.*)$`)
	archiveSufRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T[\d-]+Z(?:-\d+)?$`)
)

// LogEntry represents one redacted log line stored in memory and streamed over SSE.
type LogEntry struct {
	Seq     int    `json:"seq"`
	At      string `json:"at"`
	Level   string `json:"level"`
	Source  string `json:"source"`
	Message string `json:"message"`
}

// LogStats summarizes log disk usage and retention settings.
type LogStats struct {
	Bytes         int64 `json:"bytes"`
	Files         int   `json:"files"`
	RetentionDays int   `json:"retentionDays"`
}

// LogClearResult reports files/lines removed by pruning or clearing logs.
type LogClearResult struct {
	RemovedFiles int      `json:"removedFiles"`
	RemovedLines int      `json:"removedLines"`
	Stats        LogStats `json:"stats"`
}

// LogHubOptions configures LogHub.
type LogHubOptions struct {
	File          string
	Limit         int
	FileLimit     int64
	MaxArchives   int
	RetentionDays int
	ExtraFiles    []string
	Now           func() int64
	Secrets       func() []string
}

// LogHub maintains an in-memory ring buffer, SSE subscribers, and rotated log files.
type LogHub struct {
	file          string
	dir           string
	baseName      string
	limit         int
	fileLimit     int64
	maxArchives   int
	retentionDays int
	extraFiles    []string
	now           func() int64
	secrets       func() []string

	mu          sync.Mutex
	entries     []LogEntry
	seq         int
	subscribers map[chan LogEntry]struct{}
	f           *os.File
	fileBytes   int64
}

// NewLogHub creates an uninitialized LogHub.
func NewLogHub(opts LogHubOptions) *LogHub {
	limit := opts.Limit
	if limit <= 0 {
		limit = 600
	}
	fileLimit := opts.FileLimit
	if fileLimit <= 0 {
		fileLimit = 2 * 1024 * 1024
	}
	maxArchives := opts.MaxArchives
	if maxArchives <= 0 {
		maxArchives = 50
	}
	retention := opts.RetentionDays
	if retention < 1 || retention > 365 {
		retention = 30
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	secretsFn := opts.Secrets
	if secretsFn == nil {
		secretsFn = func() []string { return nil }
	}
	dir := ""
	baseName := ""
	if opts.File != "" {
		dir = filepath.Dir(opts.File)
		baseName = filepath.Base(opts.File)
	}
	return &LogHub{
		file:          opts.File,
		dir:           dir,
		baseName:      baseName,
		limit:         limit,
		fileLimit:     fileLimit,
		maxArchives:   maxArchives,
		retentionDays: retention,
		extraFiles:    opts.ExtraFiles,
		now:           nowFn,
		secrets:       secretsFn,
		entries:       []LogEntry{},
		subscribers:   make(map[chan LogEntry]struct{}),
	}
}

// Init opens the active log file and rotates it if already over fileLimit.
func (h *LogHub) Init() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.file == "" {
		return nil
	}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(h.file); err == nil {
		h.fileBytes = info.Size()
	} else {
		h.fileBytes = 0
	}
	if h.fileBytes > h.fileLimit {
		if err := h.rotateLocked(); err != nil {
			return err
		}
	} else {
		if err := h.openLocked(); err != nil {
			return err
		}
	}
	h.loadRecentLocked()
	return nil
}

func (h *LogHub) loadRecentLocked() {
	active, archives := h.listManagedFilesLocked()
	var sources []string
	if len(archives) > 0 {
		sources = append(sources, archives[len(archives)-1])
	}
	if active != "" {
		sources = append(sources, active)
	}
	const maxReadBytes int64 = 512 * 1024
	var parsed []LogEntry
	for _, p := range sources {
		raw, err := readFileTail(p, maxReadBytes)
		if err != nil || len(raw) == 0 {
			continue
		}
		for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
			if m := logLineParse.FindStringSubmatch(line); m != nil {
				parsed = append(parsed, LogEntry{
					At:      m[1],
					Level:   m[2],
					Source:  m[3],
					Message: clampString(m[4], 4000),
				})
			}
		}
	}
	if len(parsed) > h.limit {
		parsed = parsed[len(parsed)-h.limit:]
	}
	for i := range parsed {
		h.seq++
		parsed[i].Seq = h.seq
	}
	h.entries = append(h.entries, parsed...)
	if len(h.entries) > h.limit {
		h.entries = h.entries[len(h.entries)-h.limit:]
	}
}

func readFileTail(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() == 0 {
		return nil, err
	}
	size := info.Size()
	start := int64(0)
	if size > maxBytes {
		start = size - maxBytes
	}
	if _, err := f.Seek(start, 0); err != nil {
		return nil, err
	}
	buf := make([]byte, size-start)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, err
	}
	buf = buf[:n]
	if start > 0 {
		if idx := strings.IndexByte(string(buf), '\n'); idx >= 0 && idx+1 < len(buf) {
			buf = buf[idx+1:]
		}
	}
	return buf, nil
}

// SetRetentionDays updates the retention window (1–365 days).
func (h *LogHub) SetRetentionDays(days int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if days >= 1 && days <= 365 {
		h.retentionDays = days
	}
}

func (h *LogHub) openLocked() error {
	if h.file == "" {
		return nil
	}
	f, err := os.OpenFile(h.file, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	h.f = f
	return nil
}

func (h *LogHub) closeFileLocked() {
	if h.f != nil {
		_ = h.f.Close()
		h.f = nil
	}
}

func (h *LogHub) isManagedArchiveName(name string) bool {
	if h.baseName == "" || !strings.HasPrefix(name, h.baseName+".") {
		return false
	}
	suffix := strings.TrimPrefix(name, h.baseName+".")
	return suffix == "1" || archiveSufRe.MatchString(suffix)
}

func (h *LogHub) listManagedFilesLocked() (string, []string) {
	if h.dir == "" {
		return "", nil
	}
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return "", nil
	}
	active := ""
	archives := []string{}
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		full := filepath.Join(h.dir, entry.Name())
		if entry.Name() == h.baseName {
			active = full
		} else if h.isManagedArchiveName(entry.Name()) {
			archives = append(archives, full)
		}
	}
	sort.Strings(archives)
	return active, archives
}

type extraFileInfo struct {
	path string
	info os.FileInfo
}

func (h *LogHub) listExtraFilesLocked() []extraFileInfo {
	if h.dir == "" || len(h.extraFiles) == 0 {
		return nil
	}
	absDir, err := filepath.Abs(h.dir)
	if err != nil {
		return nil
	}
	var out []extraFileInfo
	for _, raw := range h.extraFiles {
		if raw == "" {
			continue
		}
		target, err := filepath.Abs(raw)
		if err != nil || !IsInside(absDir, target) || target == absDir {
			continue
		}
		info, err := os.Lstat(target)
		if err == nil && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			out = append(out, extraFileInfo{path: target, info: info})
		}
	}
	return out
}

func (h *LogHub) rotateLocked() error {
	if h.file == "" || h.fileBytes <= h.fileLimit {
		return nil
	}
	h.closeFileLocked()
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(time.UnixMilli(h.now()).UTC().Format("2006-01-02T15:04:05.000Z"))
	target := h.file + "." + stamp
	for suffix := 1; ; suffix++ {
		if _, err := os.Lstat(target); os.IsNotExist(err) {
			break
		}
		target = fmt.Sprintf("%s.%s-%d", h.file, stamp, suffix)
	}
	_ = os.Rename(h.file, target)
	_, archives := h.listManagedFilesLocked()
	if len(archives) > h.maxArchives {
		for _, old := range archives[:len(archives)-h.maxArchives] {
			_ = os.Remove(old)
		}
	}
	h.fileBytes = 0
	return h.openLocked()
}

// Add redacts, appends, stores, and fans out a log entry.
func (h *LogHub) Add(level, message, source string) LogEntry {
	if _, ok := logLevelRank[level]; !ok {
		level = "info"
	}
	if source == "" {
		source = "app"
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	h.seq++
	entry := LogEntry{
		Seq:     h.seq,
		At:      time.UnixMilli(h.now()).UTC().Format("2006-01-02T15:04:05.000Z"),
		Level:   level,
		Source:  source,
		Message: clampString(Redact(message, h.secrets()), 4000),
	}
	h.entries = append(h.entries, entry)
	if len(h.entries) > h.limit {
		h.entries = h.entries[len(h.entries)-h.limit:]
	}
	for ch := range h.subscribers {
		select {
		case ch <- entry:
		default:
		}
	}
	if h.f != nil {
		line := fmt.Sprintf("%s [%s] %s: %s\n", entry.At, entry.Level, entry.Source, entry.Message)
		if n, err := h.f.WriteString(line); err == nil {
			h.fileBytes += int64(n)
			if h.fileBytes > h.fileLimit {
				_ = h.rotateLocked()
			}
		}
	}
	return entry
}

func (h *LogHub) readStatsLocked() LogStats {
	stats := LogStats{RetentionDays: h.retentionDays}
	if h.dir == "" {
		return stats
	}
	active, archives := h.listManagedFilesLocked()
	all := make([]string, 0, len(archives)+1)
	if active != "" {
		all = append(all, active)
	}
	all = append(all, archives...)
	for _, p := range all {
		if info, err := os.Lstat(p); err == nil && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			stats.Bytes += info.Size()
			stats.Files++
		}
	}
	for _, extra := range h.listExtraFilesLocked() {
		stats.Bytes += extra.info.Size()
		stats.Files++
	}
	return stats
}

// Stats returns current disk usage and retention configuration.
func (h *LogHub) Stats() LogStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.readStatsLocked()
}

func filterLogLines(content string, cutoffMs, fallbackMs int64) (string, int, int) {
	if content == "" {
		return "", 0, 0
	}
	hadTrailing := strings.HasSuffix(content, "\n")
	lines := strings.Split(content, "\n")
	if hadTrailing {
		lines = lines[:len(lines)-1]
	}
	var kept []string
	removed := 0
	lastKeep := fallbackMs >= cutoffMs
	for _, line := range lines {
		if m := isoLineRe.FindStringSubmatch(line); m != nil {
			if t, err := time.Parse(time.RFC3339Nano, m[1]); err == nil {
				lastKeep = t.UnixMilli() >= cutoffMs
			} else {
				lastKeep = fallbackMs >= cutoffMs
			}
		}
		if lastKeep {
			kept = append(kept, line)
		} else {
			removed++
		}
	}
	text := ""
	if len(kept) > 0 {
		text = strings.Join(kept, "\n")
		if hadTrailing {
			text += "\n"
		}
	}
	return text, len(kept), removed
}

// PruneOlderThan removes in-memory entries, archives, and log lines older than days.
func (h *LogHub) PruneOlderThan(days int) (LogClearResult, error) {
	if days <= 0 {
		return LogClearResult{}, fmt.Errorf("无效的日志保留天数")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	cutoffMs := h.now() - int64(days)*dayMs
	keptEntries := make([]LogEntry, 0, len(h.entries))
	for _, e := range h.entries {
		if t, err := time.Parse(time.RFC3339Nano, e.At); err != nil || t.UnixMilli() >= cutoffMs {
			keptEntries = append(keptEntries, e)
		}
	}
	h.entries = keptEntries

	removedFiles := 0
	removedLines := 0
	if h.dir != "" {
		active, archives := h.listManagedFilesLocked()
		for _, archive := range archives {
			info, err := os.Lstat(archive)
			if err != nil {
				continue
			}
			mtimeMs := info.ModTime().UnixMilli()
			if mtimeMs < cutoffMs {
				_ = os.Remove(archive)
				removedFiles++
				continue
			}
			raw, err := os.ReadFile(archive)
			if err != nil {
				continue
			}
			text, keptCount, rem := filterLogLines(string(raw), cutoffMs, mtimeMs)
			if keptCount == 0 {
				_ = os.Remove(archive)
				removedFiles++
				removedLines += rem
			} else if rem > 0 {
				_ = AtomicWrite(archive, []byte(text), 0o600)
				removedLines += rem
			}
		}
		if active != "" {
			h.closeFileLocked()
			if info, err := os.Lstat(active); err == nil && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				if raw, err := os.ReadFile(active); err == nil {
					text, _, rem := filterLogLines(string(raw), cutoffMs, info.ModTime().UnixMilli())
					if rem > 0 {
						_ = AtomicWrite(active, []byte(text), 0o600)
						removedLines += rem
					}
				}
			}
			if info, err := os.Stat(active); err == nil {
				h.fileBytes = info.Size()
			} else {
				h.fileBytes = 0
			}
			_ = h.openLocked()
		}
		for _, extra := range h.listExtraFilesLocked() {
			if extra.info.Size() > 0 && extra.info.ModTime().UnixMilli() < cutoffMs {
				_ = os.Truncate(extra.path, 0)
				removedFiles++
			}
		}
	}
	return LogClearResult{
		RemovedFiles: removedFiles,
		RemovedLines: removedLines,
		Stats:        h.readStatsLocked(),
	}, nil
}

// ClearAll wipes in-memory entries, rotated archives, active log file, and extra log files.
func (h *LogHub) ClearAll() LogClearResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries = []LogEntry{}
	removedFiles := 0
	if h.dir != "" {
		active, archives := h.listManagedFilesLocked()
		for _, archive := range archives {
			_ = os.Remove(archive)
			removedFiles++
		}
		if active != "" {
			h.closeFileLocked()
			_ = AtomicWrite(active, nil, 0o600)
			h.fileBytes = 0
			_ = h.openLocked()
		}
		for _, extra := range h.listExtraFilesLocked() {
			if extra.info.Size() > 0 {
				_ = os.Truncate(extra.path, 0)
			}
		}
	}
	return LogClearResult{
		RemovedFiles: removedFiles,
		RemovedLines: 0,
		Stats:        h.readStatsLocked(),
	}
}

// History returns up to limit recent entries filtered by minLevel.
func (h *LogHub) History(limit int, minLevel string) []LogEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	if limit <= 0 {
		limit = 300
	}
	if limit > h.limit {
		limit = h.limit
	}
	floor, hasFloor := logLevelRank[minLevel]
	var filtered []LogEntry
	if !hasFloor {
		filtered = h.entries
	} else {
		filtered = make([]LogEntry, 0, len(h.entries))
		for _, e := range h.entries {
			if logLevelRank[e.Level] >= floor {
				filtered = append(filtered, e)
			}
		}
	}
	if len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	out := make([]LogEntry, len(filtered))
	copy(out, filtered)
	return out
}

// Subscribe registers a buffered channel for live log entries and returns an unsubscribe function.
func (h *LogHub) Subscribe() (<-chan LogEntry, func()) {
	ch := make(chan LogEntry, 64)
	h.mu.Lock()
	h.subscribers[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.subscribers[ch]; ok {
			delete(h.subscribers, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

// Close disconnects all subscribers and closes the active log file.
func (h *LogHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subscribers {
		delete(h.subscribers, ch)
		close(ch)
	}
	h.closeFileLocked()
}
