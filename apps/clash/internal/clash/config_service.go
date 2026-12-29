package clash

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	subscriptionURLMax = 2048
	subscriptionNameMx = 60
	backupKeep         = 10
)

var (
	backupNameRe    = regexp.MustCompile(`(?i)^[0-9T-]+-[a-z0-9-]+\.yaml$`)
	controlCharRe   = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	nonAlnumDashRe  = regexp.MustCompile(`[^a-zA-Z0-9-]`)
)

// ConfigMeta tracks which config source (default or a subscription) is active.
type ConfigMeta struct {
	ActiveKind           string `json:"activeKind"`
	ActiveSubscriptionID string `json:"activeSubscriptionId"`
	DefaultKind          string `json:"defaultKind"`
	DefaultUpdatedAt     string `json:"defaultUpdatedAt"`
	UpdatedAt            string `json:"updatedAt"`
	// Legacy fields read on migration only.
	LegacyKind           string `json:"kind,omitempty"`
	LegacySubscriptionID string `json:"subscriptionId,omitempty"`
}

// SubscriptionRecord is persisted in subscriptions.json.
type SubscriptionRecord struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	URL                 string `json:"url"`
	IntervalHours       int    `json:"intervalHours"`
	AllowPrivateNetwork bool   `json:"allowPrivateNetwork"`
	CreatedAt           string `json:"createdAt"`
	UpdatedAt           string `json:"updatedAt"`
	LastError           string `json:"lastError"`
	Size                int64  `json:"size"`
	ETag                string `json:"etag"`
	LastModified        string `json:"lastModified"`
	AppliedAt           string `json:"appliedAt"`
	AttemptedAt         string `json:"attemptedAt"`
}

// SubscriptionView is the redacted view returned by list/update APIs.
type SubscriptionView struct {
	ID                  string      `json:"id"`
	Name                string      `json:"name"`
	URLMasked           string      `json:"urlMasked"`
	IntervalHours       int         `json:"intervalHours"`
	AllowPrivateNetwork bool        `json:"allowPrivateNetwork"`
	CreatedAt           string      `json:"createdAt"`
	UpdatedAt           string      `json:"updatedAt"`
	LastError           string      `json:"lastError"`
	Size                int64       `json:"size"`
	Applied             bool        `json:"applied"`
	Info                *ConfigInfo `json:"info,omitempty"`
}

// SubscriptionDetailView includes the raw URL for editing.
type SubscriptionDetailView struct {
	SubscriptionView
	URL string `json:"url"`
}

// BackupEntry describes one stored backup file.
type BackupEntry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Size  int64  `json:"size"`
}

// DefaultConfigView holds the user's default.yaml and metadata.
type DefaultConfigView struct {
	Source    string     `json:"source"`
	Info      ConfigInfo `json:"info"`
	UpdatedAt string     `json:"updatedAt"`
	Kind      string     `json:"kind"`
	Size      int64      `json:"size"`
}

// ActiveConfigView holds the currently active config (default or subscription).
type ActiveConfigView struct {
	Kind           string
	SubscriptionID string
	Name           string
	RawSource      string
	Source         string
	Augmented      []string
	Info           ConfigInfo
	UpdatedAt      string
	Size           int64
}

// SaveDefaultResult is returned by SaveDefault for rollback support.
type SaveDefaultResult struct {
	Unchanged    bool
	Previous     string
	PreviousMeta ConfigMeta
	View         DefaultConfigView
}

// SubscriptionPreview is returned by PreviewSubscription.
type SubscriptionPreview struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Source    string     `json:"source"`
	Info      ConfigInfo `json:"info"`
	LooksJSON bool       `json:"looksJSON"`
	UpdatedAt string     `json:"updatedAt"`
	Size      int64      `json:"size"`
	Augmented []string   `json:"augmented"`
}

// NormalizeSubscriptionName validates a subscription display name.
func NormalizeSubscriptionName(value string) (string, error) {
	name := strings.TrimSpace(value)
	if name == "" || len([]rune(name)) > subscriptionNameMx || controlCharRe.MatchString(name) {
		return "", fail(fmt.Sprintf("订阅名称须为 1–%d 个可见字符", subscriptionNameMx), http.StatusBadRequest)
	}
	return name, nil
}

// ValidateSubscriptionURL validates an HTTP/HTTPS subscription URL without embedded credentials.
func ValidateSubscriptionURL(value string) (string, error) {
	if len(value) > subscriptionURLMax {
		return "", fail("订阅地址无效", http.StatusBadRequest)
	}
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u.Host == "" {
		return "", fail("订阅地址必须是有效的 HTTP/HTTPS 地址", http.StatusBadRequest)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fail("订阅地址只支持 HTTP/HTTPS", http.StatusBadRequest)
	}
	if u.User != nil {
		return "", fail("订阅地址不能包含用户名或密码", http.StatusBadRequest)
	}
	return u.String(), nil
}

// NormalizeInterval validates subscription auto-update interval (0–168 hours).
func NormalizeInterval(value int) (int, error) {
	if value < 0 || value > 168 {
		return 0, fail("订阅更新间隔须为 0–168 小时，0 表示不自动更新", http.StatusBadRequest)
	}
	return value, nil
}

// IsPrivateAddress reports whether address is loopback, private, link-local, multicast, or invalid.
// 198.18.0.0/15 (mihomo fake-ip range) is intentionally allowed.
func IsPrivateAddress(address string) bool {
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return true
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	if addr.Is4() {
		b := addr.As4()
		switch {
		case b[0] == 0:
			return true
		case b[0] == 10:
			return true
		case b[0] == 100 && b[1] >= 64 && b[1] <= 127:
			return true
		case b[0] == 127:
			return true
		case b[0] == 169 && b[1] == 254:
			return true
		case b[0] == 172 && b[1] >= 16 && b[1] <= 31:
			return true
		case b[0] == 192 && b[1] == 168:
			return true
		case b[0] >= 224:
			return true
		}
		return false
	}
	return addr.IsLoopback() || addr.IsUnspecified() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast()
}

// HostResolver resolves a hostname to IP strings (overridable in tests).
type HostResolver func(ctx context.Context, host string) ([]string, error)

// ConfigService manages default.yaml, subscriptions, backups, and runtime config rendering.
type ConfigService struct {
	Root             string
	SocketPath       string
	Secret           string
	LogLevel         string
	Fetcher          RequestFunc
	Resolver         HostResolver
	ConfigDir        string
	DefaultFile      string
	LegacyConfigFile string
	MetaFile         string
	BackupDir        string
	SubscriptionDir  string
	SubscriptionFile string

	Subscriptions []SubscriptionRecord
	MigratedInfo  *ConfigInfo
	Meta          ConfigMeta
}

// NewConfigService constructs an uninitialized ConfigService.
func NewConfigService(root, socketPath, secret, logLevel string, fetcher RequestFunc, resolver HostResolver) *ConfigService {
	if logLevel == "" {
		logLevel = "info"
	}
	if resolver == nil {
		resolver = func(ctx context.Context, host string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, host)
		}
	}
	return &ConfigService{
		Root:             root,
		SocketPath:       socketPath,
		Secret:           secret,
		LogLevel:         logLevel,
		Fetcher:          fetcher,
		Resolver:         resolver,
		ConfigDir:        filepath.Join(root, "config"),
		DefaultFile:      filepath.Join(root, "config", "default.yaml"),
		LegacyConfigFile: filepath.Join(root, "config", "config.yaml"),
		MetaFile:         filepath.Join(root, "config", "meta.json"),
		BackupDir:        filepath.Join(root, "backups"),
		SubscriptionDir:  filepath.Join(root, "subscriptions"),
		SubscriptionFile: filepath.Join(root, "subscriptions.json"),
		Subscriptions:    []SubscriptionRecord{},
		Meta: ConfigMeta{
			ActiveKind:  "default",
			DefaultKind: "default",
		},
	}
}

// Init creates directories, loads subscriptions and meta, and migrates legacy config.yaml if present.
func (s *ConfigService) Init() error {
	for _, dir := range []string{s.Root, s.ConfigDir, s.BackupDir, s.SubscriptionDir} {
		if err := EnsureDir(dir, 0o700); err != nil {
			return err
		}
	}
	var storedSubs struct {
		Subscriptions []SubscriptionRecord `json:"subscriptions"`
	}
	if ok, err := ReadJSON(s.SubscriptionFile, &storedSubs); err != nil {
		return err
	} else if ok {
		for _, item := range storedSubs.Subscriptions {
			if item.ID != "" {
				s.Subscriptions = append(s.Subscriptions, item)
			}
		}
	}

	var storedMeta ConfigMeta
	hasMeta, err := ReadJSON(s.MetaFile, &storedMeta)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")

	hasDefault, err := PathExists(s.DefaultFile)
	if err != nil {
		return err
	}
	if !hasDefault {
		legacyBytes, legacyErr := os.ReadFile(s.LegacyConfigFile)
		if legacyErr == nil {
			legacySource := string(legacyBytes)
			info := ParseConfigInfo(legacySource)
			s.MigratedInfo = &info
			legacySubID := ""
			if hasMeta && storedMeta.LegacyKind == "subscription" {
				legacySubID = storedMeta.LegacySubscriptionID
			}
			hasLegacySub := legacySubID != "" && s.hasSubscription(legacySubID)
			legacySubFileExists := false
			if hasLegacySub {
				if _, statErr := os.Stat(filepath.Join(s.SubscriptionDir, legacySubID+".yaml")); statErr == nil {
					legacySubFileExists = true
				}
			}
			if hasLegacySub && legacySubFileExists {
				if err := AtomicWrite(s.DefaultFile, []byte(DefaultConfig()), 0o600); err != nil {
					return err
				}
				updatedAt := now
				if hasMeta && storedMeta.UpdatedAt != "" {
					updatedAt = storedMeta.UpdatedAt
				}
				s.Meta = ConfigMeta{
					ActiveKind:           "subscription",
					ActiveSubscriptionID: legacySubID,
					DefaultKind:          "default",
					DefaultUpdatedAt:     now,
					UpdatedAt:            updatedAt,
				}
			} else {
				if err := AtomicWrite(s.DefaultFile, legacyBytes, 0o600); err != nil {
					return err
				}
				defKind := "manual"
				if hasMeta && storedMeta.LegacyKind != "" {
					defKind = storedMeta.LegacyKind
				}
				updatedAt := now
				if hasMeta && storedMeta.UpdatedAt != "" {
					updatedAt = storedMeta.UpdatedAt
				}
				s.Meta = ConfigMeta{
					ActiveKind:       "default",
					DefaultKind:      defKind,
					DefaultUpdatedAt: updatedAt,
					UpdatedAt:        updatedAt,
				}
			}
			if err := s.saveMeta(); err != nil {
				return err
			}
			_ = os.Remove(s.LegacyConfigFile)
		} else if os.IsNotExist(legacyErr) {
			if err := AtomicWrite(s.DefaultFile, []byte(DefaultConfig()), 0o600); err != nil {
				return err
			}
			s.Meta = ConfigMeta{
				ActiveKind:       "default",
				DefaultKind:      "default",
				DefaultUpdatedAt: now,
				UpdatedAt:        now,
			}
			if err := s.saveMeta(); err != nil {
				return err
			}
		} else {
			return legacyErr
		}
	} else {
		activeKind := "default"
		if hasMeta && (storedMeta.ActiveKind == "subscription" || storedMeta.LegacyKind == "subscription") {
			activeKind = "subscription"
		}
		activeSubID := ""
		if activeKind == "subscription" {
			activeSubID = firstNonEmpty(storedMeta.ActiveSubscriptionID, storedMeta.LegacySubscriptionID)
		}
		fallbackToDefault := activeKind == "subscription" && !s.hasSubscription(activeSubID)
		if fallbackToDefault {
			activeKind = "default"
			activeSubID = ""
		}
		defKind := "default"
		if hasMeta && storedMeta.DefaultKind != "" {
			defKind = storedMeta.DefaultKind
		} else if hasMeta && storedMeta.LegacyKind != "" && storedMeta.LegacyKind != "subscription" {
			defKind = storedMeta.LegacyKind
		}
		defUpdated := firstNonEmpty(storedMeta.DefaultUpdatedAt, storedMeta.UpdatedAt, now)
		updated := firstNonEmpty(storedMeta.UpdatedAt, storedMeta.DefaultUpdatedAt, now)
		s.Meta = ConfigMeta{
			ActiveKind:           activeKind,
			ActiveSubscriptionID: activeSubID,
			DefaultKind:          defKind,
			DefaultUpdatedAt:     defUpdated,
			UpdatedAt:            updated,
		}
		if fallbackToDefault || !hasMeta || storedMeta.ActiveKind == "" {
			if err := s.saveMeta(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *ConfigService) saveMeta() error {
	clean := ConfigMeta{
		ActiveKind:           s.Meta.ActiveKind,
		ActiveSubscriptionID: s.Meta.ActiveSubscriptionID,
		DefaultKind:          s.Meta.DefaultKind,
		DefaultUpdatedAt:     s.Meta.DefaultUpdatedAt,
		UpdatedAt:            s.Meta.UpdatedAt,
	}
	return AtomicJSON(s.MetaFile, clean, 0o600)
}

func (s *ConfigService) hasSubscription(id string) bool {
	for _, item := range s.Subscriptions {
		if item.ID == id {
			return true
		}
	}
	return false
}

// ReadDefault reads default.yaml and its metadata.
func (s *ConfigService) ReadDefault() (DefaultConfigView, error) {
	raw, err := os.ReadFile(s.DefaultFile)
	if err != nil {
		return DefaultConfigView{}, err
	}
	info, err := os.Stat(s.DefaultFile)
	if err != nil {
		return DefaultConfigView{}, err
	}
	src := string(raw)
	return DefaultConfigView{
		Source:    src,
		Info:      ParseConfigInfo(src),
		UpdatedAt: firstNonEmpty(s.Meta.DefaultUpdatedAt, s.Meta.UpdatedAt),
		Kind:      firstNonEmpty(s.Meta.DefaultKind, "default"),
		Size:      info.Size(),
	}, nil
}

// DefaultSource reads default.yaml, returning DefaultConfig() if missing.
func (s *ConfigService) DefaultSource() (string, error) {
	raw, err := os.ReadFile(s.DefaultFile)
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultConfig(), nil
		}
		return "", err
	}
	return string(raw), nil
}

// ReadActive returns the currently active configuration (subscription or default).
func (s *ConfigService) ReadActive() (ActiveConfigView, error) {
	if s.Meta.ActiveKind == "subscription" && s.Meta.ActiveSubscriptionID != "" {
		if item, err := s.FindSubscription(s.Meta.ActiveSubscriptionID); err == nil {
			if rawSrc, readErr := s.ReadSubscriptionContent(item.ID); readErr == nil {
				aug := AugmentSubscriptionConfig(rawSrc)
				return ActiveConfigView{
					Kind:           "subscription",
					SubscriptionID: item.ID,
					Name:           item.Name,
					RawSource:      rawSrc,
					Source:         aug.Source,
					Augmented:      aug.Added,
					Info:           ParseConfigInfo(aug.Source),
					UpdatedAt:      firstNonEmpty(item.UpdatedAt, s.Meta.UpdatedAt, item.CreatedAt),
					Size:           int64(len(rawSrc)),
				}, nil
			}
		}
	}
	def, err := s.ReadDefault()
	if err != nil {
		return ActiveConfigView{}, err
	}
	return ActiveConfigView{
		Kind:      "default",
		Name:      "默认配置",
		RawSource: def.Source,
		Source:    def.Source,
		Augmented: []string{},
		Info:      def.Info,
		UpdatedAt: def.UpdatedAt,
		Size:      def.Size,
	}, nil
}

// WriteRuntime composes and atomically writes the runtime config file.
func (s *ConfigService) WriteRuntime(file string, opts RuntimeComposeOptions, sourceOverride string) (string, error) {
	src := sourceOverride
	if src == "" {
		active, err := s.ReadActive()
		if err != nil {
			return "", err
		}
		src = active.Source
	}
	if opts.SocketPath == "" {
		opts.SocketPath = s.SocketPath
	}
	if opts.Secret == "" {
		opts.Secret = s.Secret
	}
	if opts.LogLevel == "" {
		opts.LogLevel = s.LogLevel
	}
	content, err := ComposeRuntimeConfig(src, opts)
	if err != nil {
		return "", err
	}
	if err := AtomicWrite(file, []byte(content), 0o600); err != nil {
		return "", err
	}
	return content, nil
}

// Backup saves a timestamped copy of default.yaml and prunes old backups.
func (s *ConfigService) Backup(reason string) (string, error) {
	src, err := s.DefaultSource()
	if err != nil {
		return "", err
	}
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	cleanReason := nonAlnumDashRe.ReplaceAllString(reason, "")
	if len(cleanReason) > 20 {
		cleanReason = cleanReason[:20]
	}
	if cleanReason == "" {
		cleanReason = "manual"
	}
	name := fmt.Sprintf("%s-%s.yaml", stamp, cleanReason)
	if err := AtomicWrite(filepath.Join(s.BackupDir, name), []byte(src), 0o600); err != nil {
		return "", err
	}
	_ = s.pruneBackups()
	return name, nil
}

func (s *ConfigService) pruneBackups() error {
	entries, err := os.ReadDir(s.BackupDir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if backupNameRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) > backupKeep {
		for _, name := range names[:len(names)-backupKeep] {
			_ = os.Remove(filepath.Join(s.BackupDir, name))
		}
	}
	return nil
}

// ListBackups returns up to 10 most recent backups sorted newest-first.
func (s *ConfigService) ListBackups() ([]BackupEntry, error) {
	entries, err := os.ReadDir(s.BackupDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if backupNameRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	if len(names) > backupKeep {
		names = names[:backupKeep]
	}
	out := make([]BackupEntry, 0, len(names))
	for _, name := range names {
		info, err := os.Stat(filepath.Join(s.BackupDir, name))
		if err != nil {
			continue
		}
		out = append(out, BackupEntry{
			ID:    name,
			Label: strings.TrimSuffix(name, ".yaml"),
			Size:  info.Size(),
		})
	}
	return out, nil
}

// RestoreBackup loads a backup file and saves it as default.yaml.
func (s *ConfigService) RestoreBackup(id string) (SaveDefaultResult, error) {
	if !backupNameRe.MatchString(id) {
		return SaveDefaultResult{}, fail("备份标识无效", http.StatusBadRequest)
	}
	raw, err := os.ReadFile(filepath.Join(s.BackupDir, id))
	if err != nil {
		return SaveDefaultResult{}, err
	}
	return s.SaveDefault(string(raw), "restore")
}

// DeleteBackup removes a backup file.
func (s *ConfigService) DeleteBackup(id string) error {
	if !backupNameRe.MatchString(id) {
		return fail("备份标识无效", http.StatusBadRequest)
	}
	return os.Remove(filepath.Join(s.BackupDir, id))
}

// SaveDefault validates, backs up, and atomically writes default.yaml.
func (s *ConfigService) SaveDefault(source, kind string) (SaveDefaultResult, error) {
	if kind == "" {
		kind = "manual"
	}
	if err := ValidateConfigSource(source); err != nil {
		return SaveDefaultResult{}, err
	}
	previous, err := s.DefaultSource()
	if err != nil {
		return SaveDefaultResult{}, err
	}
	prevMeta := s.Meta
	if source == previous {
		view, err := s.ReadDefault()
		return SaveDefaultResult{Unchanged: true, Previous: previous, PreviousMeta: prevMeta, View: view}, err
	}
	if strings.TrimSpace(previous) != "" {
		if _, err := s.Backup("pre-save"); err != nil {
			return SaveDefaultResult{}, err
		}
	}
	if err := AtomicWrite(s.DefaultFile, []byte(source), 0o600); err != nil {
		return SaveDefaultResult{}, err
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	s.Meta.DefaultKind = kind
	s.Meta.DefaultUpdatedAt = now
	if s.Meta.ActiveKind == "default" {
		s.Meta.UpdatedAt = now
	}
	if err := s.saveMeta(); err != nil {
		return SaveDefaultResult{}, err
	}
	view, err := s.ReadDefault()
	return SaveDefaultResult{Unchanged: false, Previous: previous, PreviousMeta: prevMeta, View: view}, err
}

// RollbackDefault restores default.yaml and metadata after a failed apply.
func (s *ConfigService) RollbackDefault(saved SaveDefaultResult) error {
	if err := AtomicWrite(s.DefaultFile, []byte(saved.Previous), 0o600); err != nil {
		return err
	}
	s.Meta = saved.PreviousMeta
	return s.saveMeta()
}

// SetActive switches the active config source between "default" and "subscription".
func (s *ConfigService) SetActive(kind, subscriptionID string) (ConfigMeta, error) {
	if kind != "default" && kind != "subscription" {
		return ConfigMeta{}, fail("配置源类型无效", http.StatusBadRequest)
	}
	if kind == "subscription" {
		if _, err := s.FindSubscription(subscriptionID); err != nil {
			return ConfigMeta{}, err
		}
		if _, err := s.ReadSubscriptionContent(subscriptionID); err != nil {
			return ConfigMeta{}, err
		}
	}
	prev := s.Meta
	s.Meta.ActiveKind = kind
	if kind == "subscription" {
		s.Meta.ActiveSubscriptionID = subscriptionID
	} else {
		s.Meta.ActiveSubscriptionID = ""
	}
	s.Meta.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if err := s.saveMeta(); err != nil {
		return ConfigMeta{}, err
	}
	return prev, nil
}

// RollbackActive restores previous active source metadata.
func (s *ConfigService) RollbackActive(prev ConfigMeta) error {
	s.Meta = prev
	return s.saveMeta()
}

// SubscriptionViewOf builds the redacted API view for one subscription.
func (s *ConfigService) SubscriptionViewOf(item SubscriptionRecord) SubscriptionView {
	return SubscriptionView{
		ID:                  item.ID,
		Name:                item.Name,
		URLMasked:           MaskURL(item.URL),
		IntervalHours:       item.IntervalHours,
		AllowPrivateNetwork: item.AllowPrivateNetwork,
		CreatedAt:           item.CreatedAt,
		UpdatedAt:           item.UpdatedAt,
		LastError:           item.LastError,
		Size:                item.Size,
		Applied:             s.Meta.ActiveKind == "subscription" && s.Meta.ActiveSubscriptionID == item.ID,
	}
}

// ListSubscriptions returns all subscriptions sorted by creation time.
func (s *ConfigService) ListSubscriptions() []SubscriptionView {
	out := make([]SubscriptionView, 0, len(s.Subscriptions))
	for _, item := range s.Subscriptions {
		out = append(out, s.SubscriptionViewOf(item))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out
}

func (s *ConfigService) persistSubscriptions() error {
	return AtomicJSON(s.SubscriptionFile, map[string]any{"subscriptions": s.Subscriptions}, 0o600)
}

// FindSubscription locates a subscription by ID.
func (s *ConfigService) FindSubscription(id string) (*SubscriptionRecord, error) {
	if _, err := SafeID(id, "订阅标识"); err != nil {
		return nil, err
	}
	for i := range s.Subscriptions {
		if s.Subscriptions[i].ID == id {
			return &s.Subscriptions[i], nil
		}
	}
	return nil, fail("订阅不存在", http.StatusNotFound)
}

// SubscriptionDetail returns the full editable subscription view including raw URL.
func (s *ConfigService) SubscriptionDetail(id string) (SubscriptionDetailView, error) {
	item, err := s.FindSubscription(id)
	if err != nil {
		return SubscriptionDetailView{}, err
	}
	return SubscriptionDetailView{
		SubscriptionView: s.SubscriptionViewOf(*item),
		URL:              item.URL,
	}, nil
}

// AddSubscriptionInput holds fields for adding or updating a subscription.
type AddSubscriptionInput struct {
	Name                *string `json:"name"`
	URL                 *string `json:"url"`
	IntervalHours       *int    `json:"intervalHours"`
	AllowPrivateNetwork *bool   `json:"allowPrivateNetwork"`
}

// AddSubscription creates a subscription and immediately attempts an initial fetch.
func (s *ConfigService) AddSubscription(ctx context.Context, input AddSubscriptionInput) (SubscriptionView, error) {
	nameStr := ""
	if input.Name != nil {
		nameStr = *input.Name
	}
	name, err := NormalizeSubscriptionName(nameStr)
	if err != nil {
		return SubscriptionView{}, err
	}
	urlStr := ""
	if input.URL != nil {
		urlStr = *input.URL
	}
	validURL, err := ValidateSubscriptionURL(urlStr)
	if err != nil {
		return SubscriptionView{}, err
	}
	interval := 0
	if input.IntervalHours != nil {
		interval = *input.IntervalHours
	}
	interval, err = NormalizeInterval(interval)
	if err != nil {
		return SubscriptionView{}, err
	}
	allowPrivate := input.AllowPrivateNetwork != nil && *input.AllowPrivateNetwork
	for _, existing := range s.Subscriptions {
		if existing.Name == name {
			return SubscriptionView{}, fail("已存在同名订阅", http.StatusBadRequest)
		}
	}
	item := SubscriptionRecord{
		ID:                  fmt.Sprintf("sub-%s-%s", strconv.FormatInt(time.Now().UnixMilli(), 36), RandomSecret(3)),
		Name:                name,
		URL:                 validURL,
		IntervalHours:       interval,
		AllowPrivateNetwork: allowPrivate,
		CreatedAt:           time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	s.Subscriptions = append(s.Subscriptions, item)
	if err := s.persistSubscriptions(); err != nil {
		return SubscriptionView{}, err
	}
	if updated, err := s.UpdateSubscription(ctx, item.ID); err == nil {
		return updated, nil
	}
	latest, _ := s.FindSubscription(item.ID)
	if latest != nil {
		return s.SubscriptionViewOf(*latest), nil
	}
	return s.SubscriptionViewOf(item), nil
}

// UpdateSubscriptionSettings modifies metadata of an existing subscription.
func (s *ConfigService) UpdateSubscriptionSettings(id string, input AddSubscriptionInput) (SubscriptionView, error) {
	item, err := s.FindSubscription(id)
	if err != nil {
		return SubscriptionView{}, err
	}
	next := *item
	if input.Name != nil {
		n, err := NormalizeSubscriptionName(*input.Name)
		if err != nil {
			return SubscriptionView{}, err
		}
		next.Name = n
	}
	if input.URL != nil {
		u, err := ValidateSubscriptionURL(*input.URL)
		if err != nil {
			return SubscriptionView{}, err
		}
		next.URL = u
	}
	if input.IntervalHours != nil {
		iv, err := NormalizeInterval(*input.IntervalHours)
		if err != nil {
			return SubscriptionView{}, err
		}
		next.IntervalHours = iv
	}
	if input.AllowPrivateNetwork != nil {
		next.AllowPrivateNetwork = *input.AllowPrivateNetwork
	}
	for _, entry := range s.Subscriptions {
		if entry.ID != id && entry.Name == next.Name {
			return SubscriptionView{}, fail("已存在同名订阅", http.StatusBadRequest)
		}
	}
	*item = next
	if err := s.persistSubscriptions(); err != nil {
		return SubscriptionView{}, err
	}
	return s.SubscriptionViewOf(*item), nil
}

// DeleteSubscription removes an inactive subscription and its cached YAML file.
func (s *ConfigService) DeleteSubscription(id string) error {
	item, err := s.FindSubscription(id)
	if err != nil {
		return err
	}
	if s.Meta.ActiveKind == "subscription" && s.Meta.ActiveSubscriptionID == item.ID {
		return fail("不能删除当前正在使用的订阅，请先切换到默认配置或其他订阅", http.StatusConflict)
	}
	filtered := make([]SubscriptionRecord, 0, len(s.Subscriptions)-1)
	for _, entry := range s.Subscriptions {
		if entry.ID != item.ID {
			filtered = append(filtered, entry)
		}
	}
	s.Subscriptions = filtered
	if err := s.persistSubscriptions(); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(s.SubscriptionDir, item.ID+".yaml"))
	return nil
}

// ReadSubscriptionContent reads the cached subscription YAML from disk.
func (s *ConfigService) ReadSubscriptionContent(id string) (string, error) {
	item, err := s.FindSubscription(id)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(filepath.Join(s.SubscriptionDir, item.ID+".yaml"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", fail("订阅尚未下载内容，请先更新", http.StatusConflict)
		}
		return "", err
	}
	return string(raw), nil
}

func (s *ConfigService) assertPublicHost(ctx context.Context, hostname string) error {
	host := strings.Trim(hostname, "[]")
	if _, err := netip.ParseAddr(host); err == nil {
		if IsPrivateAddress(host) {
			return fail("订阅地址指向内网或回环地址，已拒绝；如为自建服务，请在订阅编辑中开启「允许本机/内网地址」", http.StatusBadRequest)
		}
		return nil
	}
	addrs, err := s.Resolver(ctx, host)
	if err != nil {
		return fail("订阅地址域名解析失败", http.StatusBadRequest)
	}
	if len(addrs) == 0 {
		return fail("订阅地址解析到内网或回环地址，已拒绝；如为自建服务，请在订阅编辑中开启「允许本机/内网地址」", http.StatusBadRequest)
	}
	for _, addr := range addrs {
		if IsPrivateAddress(addr) {
			return fail("订阅地址解析到内网或回环地址，已拒绝；如为自建服务，请在订阅编辑中开启「允许本机/内网地址」", http.StatusBadRequest)
		}
	}
	return nil
}

func (s *ConfigService) subscriptionRequest(ctx context.Context, rawURL string, headers map[string]string, allowPrivate bool) (*http.Response, error) {
	current := rawURL
	for hop := 0; hop < 5; hop++ {
		parsed, err := url.Parse(current)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, fail("订阅重定向只支持 HTTP/HTTPS", http.StatusBadRequest)
		}
		if parsed.User != nil {
			return nil, fail("订阅重定向不能包含用户名或密码", http.StatusBadRequest)
		}
		if !allowPrivate {
			if err := s.assertPublicHost(ctx, parsed.Hostname()); err != nil {
				return nil, err
			}
		}
		reqHeaders := map[string]string{
			"user-agent": "fnos-clash-manager",
			"accept":     "text/yaml, application/yaml, text/plain, */*",
		}
		for k, v := range headers {
			reqHeaders[k] = v
		}
		resp, err := s.Fetcher(ctx, current, reqHeaders)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 || resp.StatusCode == 307 || resp.StatusCode == 308 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			if loc == "" {
				return nil, fail("订阅重定向缺少目标地址", http.StatusBadRequest)
			}
			nextURL, err := parsed.Parse(loc)
			if err != nil {
				return nil, fail("订阅重定向目标地址无效", http.StatusBadRequest)
			}
			current = nextURL.String()
			continue
		}
		return resp, nil
	}
	return nil, fail("订阅重定向次数过多", http.StatusBadRequest)
}

// DownloadSubscriptionResult holds an in-memory downloaded subscription and its previous cached content.
type DownloadSubscriptionResult struct {
	Item         *SubscriptionRecord
	Downloaded   DownloadedText
	PreviousText *string
}

// DownloadSubscription downloads and validates subscription content into memory without writing to disk.
func (s *ConfigService) DownloadSubscription(ctx context.Context, id string) (DownloadSubscriptionResult, error) {
	item, err := s.FindSubscription(id)
	if err != nil {
		return DownloadSubscriptionResult{}, err
	}
	var prevText *string
	if raw, err := os.ReadFile(filepath.Join(s.SubscriptionDir, item.ID+".yaml")); err == nil {
		str := string(raw)
		prevText = &str
	} else if !os.IsNotExist(err) {
		return DownloadSubscriptionResult{}, err
	}
	item.AttemptedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	_ = s.persistSubscriptions()

	downloaded, err := DownloadText(ctx, item.URL, func(rCtx context.Context, u string, h map[string]string) (*http.Response, error) {
		return s.subscriptionRequest(rCtx, u, h, item.AllowPrivateNetwork)
	}, 8*1024*1024, 30*time.Second, "订阅内容")
	if err != nil {
		item.LastError = err.Error()
		_ = s.persistSubscriptions()
		return DownloadSubscriptionResult{}, err
	}
	if err := ValidateConfigSource(downloaded.Text); err != nil {
		item.LastError = err.Error()
		_ = s.persistSubscriptions()
		return DownloadSubscriptionResult{}, err
	}
	return DownloadSubscriptionResult{Item: item, Downloaded: downloaded, PreviousText: prevText}, nil
}

// CommitSubscription writes downloaded subscription content to disk and updates metadata.
func (s *ConfigService) CommitSubscription(id string, downloaded DownloadedText) (SubscriptionView, error) {
	item, err := s.FindSubscription(id)
	if err != nil {
		return SubscriptionView{}, err
	}
	if err := AtomicWrite(filepath.Join(s.SubscriptionDir, item.ID+".yaml"), []byte(downloaded.Text), 0o600); err != nil {
		return SubscriptionView{}, err
	}
	item.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	item.LastError = ""
	item.Size = downloaded.Size
	item.ETag = downloaded.ETag
	item.LastModified = downloaded.LastModified
	if err := s.persistSubscriptions(); err != nil {
		return SubscriptionView{}, err
	}
	view := s.SubscriptionViewOf(*item)
	info := ParseConfigInfo(downloaded.Text)
	view.Info = &info
	return view, nil
}

// RecordSubscriptionError persists the latest subscription error message.
func (s *ConfigService) RecordSubscriptionError(id, message string) error {
	item, err := s.FindSubscription(id)
	if err != nil {
		return err
	}
	item.LastError = message
	return s.persistSubscriptions()
}

// RestoreSubscriptionRaw restores a subscription file and metadata after a failed apply.
func (s *ConfigService) RestoreSubscriptionRaw(id string, prevText *string, prevSnapshot *SubscriptionRecord) error {
	item, err := s.FindSubscription(id)
	if err != nil {
		return err
	}
	target := filepath.Join(s.SubscriptionDir, item.ID+".yaml")
	if prevText != nil {
		if err := AtomicWrite(target, []byte(*prevText), 0o600); err != nil {
			return err
		}
	} else {
		_ = os.Remove(target)
	}
	if prevSnapshot != nil {
		item.UpdatedAt = prevSnapshot.UpdatedAt
		item.Size = prevSnapshot.Size
		item.ETag = prevSnapshot.ETag
		item.LastModified = prevSnapshot.LastModified
	}
	return s.persistSubscriptions()
}

// SaveSubscriptionContentResult holds rollback data for manual subscription edits.
type SaveSubscriptionContentResult struct {
	Unchanged        bool
	PreviousText     *string
	PreviousSnapshot SubscriptionRecord
	View             SubscriptionView
}

// SaveSubscriptionContent writes manual edits to a cached subscription file.
func (s *ConfigService) SaveSubscriptionContent(id, source string) (SaveSubscriptionContentResult, error) {
	item, err := s.FindSubscription(id)
	if err != nil {
		return SaveSubscriptionContentResult{}, err
	}
	if err := ValidateConfigSource(source); err != nil {
		return SaveSubscriptionContentResult{}, err
	}
	var prevText *string
	if raw, err := os.ReadFile(filepath.Join(s.SubscriptionDir, item.ID+".yaml")); err == nil {
		str := string(raw)
		prevText = &str
	} else if !os.IsNotExist(err) {
		return SaveSubscriptionContentResult{}, err
	}
	prevSnap := *item
	if prevText != nil && *prevText == source {
		view := s.SubscriptionViewOf(*item)
		info := ParseConfigInfo(source)
		view.Info = &info
		return SaveSubscriptionContentResult{Unchanged: true, PreviousText: prevText, PreviousSnapshot: prevSnap, View: view}, nil
	}
	if err := AtomicWrite(filepath.Join(s.SubscriptionDir, item.ID+".yaml"), []byte(source), 0o600); err != nil {
		return SaveSubscriptionContentResult{}, err
	}
	item.UpdatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	item.LastError = ""
	item.Size = int64(len(source))
	item.ETag = ""
	item.LastModified = ""
	if err := s.persistSubscriptions(); err != nil {
		return SaveSubscriptionContentResult{}, err
	}
	view := s.SubscriptionViewOf(*item)
	info := ParseConfigInfo(source)
	view.Info = &info
	return SaveSubscriptionContentResult{Unchanged: false, PreviousText: prevText, PreviousSnapshot: prevSnap, View: view}, nil
}

// UpdateSubscription downloads and commits one subscription without switching active source.
func (s *ConfigService) UpdateSubscription(ctx context.Context, id string) (SubscriptionView, error) {
	res, err := s.DownloadSubscription(ctx, id)
	if err != nil {
		return SubscriptionView{}, err
	}
	return s.CommitSubscription(id, res.Downloaded)
}

// PreviewSubscription returns raw content, info, and augmentation preview for a subscription.
func (s *ConfigService) PreviewSubscription(id string) (SubscriptionPreview, error) {
	item, err := s.FindSubscription(id)
	if err != nil {
		return SubscriptionPreview{}, err
	}
	src, err := s.ReadSubscriptionContent(id)
	if err != nil {
		return SubscriptionPreview{}, err
	}
	aug := AugmentSubscriptionConfig(src)
	return SubscriptionPreview{
		ID:        item.ID,
		Name:      item.Name,
		Source:    src,
		Info:      ParseConfigInfo(src),
		LooksJSON: LooksJSON(src),
		UpdatedAt: item.UpdatedAt,
		Size:      int64(len(src)),
		Augmented: aug.Added,
	}, nil
}
