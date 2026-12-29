package clash

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	StatsVersion       = 1
	HeatmapDays        = 365
	StatsRetentionDays = 400
	EntityLimit        = 200
	TopLimit           = 20
	entityNameLimit    = 120
)

var (
	dayKeyRe      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	directTargets = map[string]bool{
		"DIRECT":      true,
		"REJECT":      true,
		"REJECT-DROP": true,
		"PASS":        true,
		"COMPATIBLE":  true,
	}
)

// ByteTotals holds upload/download byte counts.
type ByteTotals struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

// DayBucket holds per-day total, proxy, and direct byte counts.
type DayBucket struct {
	Up         int64 `json:"up"`
	Down       int64 `json:"down"`
	ProxyUp    int64 `json:"proxyUp"`
	ProxyDown  int64 `json:"proxyDown"`
	DirectUp   int64 `json:"directUp"`
	DirectDown int64 `json:"directDown"`
}

// TrafficTopology maps active proxy groups, nodes, and providers for chain classification.
type TrafficTopology struct {
	Groups    map[string]bool
	Nodes     map[string]bool
	Providers map[string]string
}

// ClassifiedChain is the classification of one connection's chain.
type ClassifiedChain struct {
	Kind     string
	Groups   []string
	Node     string
	Provider string
}

// ConnectionDelta represents one connection's incremental traffic sample.
type ConnectionDelta struct {
	Up       int64
	Down     int64
	Kind     string
	Groups   []string
	Node     string
	Provider string
}

// StatsSnapshot is persisted in stats.json.
type StatsSnapshot struct {
	Version    int                   `json:"version"`
	Cumulative ByteTotals            `json:"cumulative"`
	Session    ByteTotals            `json:"session"`
	Days       map[string]DayBucket  `json:"days"`
	Groups     map[string]ByteTotals `json:"groups"`
	Nodes      map[string]ByteTotals `json:"nodes"`
	Providers  map[string]ByteTotals `json:"providers"`
	UpdatedAt  string                `json:"updatedAt"`
}

// RankedEntity is one entry in top providers/groups/nodes rankings.
type RankedEntity struct {
	Name  string `json:"name"`
	Up    int64  `json:"up"`
	Down  int64  `json:"down"`
	Total int64  `json:"total"`
}

// DistributionBucket summarizes today or month-to-date traffic vs previous period.
type DistributionBucket struct {
	Up       int64      `json:"up"`
	Down     int64      `json:"down"`
	Proxy    ByteTotals `json:"proxy"`
	Direct   ByteTotals `json:"direct"`
	Previous ByteTotals `json:"previous"`
}

// HeatmapCell is one day cell in the 365-day heatmap grid.
type HeatmapCell struct {
	Date        string `json:"date"`
	Up          int64  `json:"up"`
	Down        int64  `json:"down"`
	Total       int64  `json:"total"`
	ProxyUp     int64  `json:"proxyUp"`
	ProxyDown   int64  `json:"proxyDown"`
	ProxyTotal  int64  `json:"proxyTotal"`
	DirectUp    int64  `json:"directUp"`
	DirectDown  int64  `json:"directDown"`
	DirectTotal int64  `json:"directTotal"`
}

// HeatmapMonth marks a month header column in the heatmap.
type HeatmapMonth struct {
	Label string `json:"label"`
	Week  int    `json:"week"`
}

// HeatmapScope summarizes total bytes and active days for one scope (all/proxy/direct).
type HeatmapScope struct {
	Total      int64 `json:"total"`
	ActiveDays int   `json:"activeDays"`
}

// HeatmapSummary is returned as part of StatsSummary.
type HeatmapSummary struct {
	Start      string                  `json:"start"`
	End        string                  `json:"end"`
	Weeks      int                     `json:"weeks"`
	Cells      []*HeatmapCell          `json:"cells"`
	Months     []HeatmapMonth          `json:"months"`
	Total      int64                   `json:"total"`
	ActiveDays int                     `json:"activeDays"`
	Scopes     map[string]HeatmapScope `json:"scopes"`
}

// StatsSummary is returned by GET /api/stats.
type StatsSummary struct {
	Cumulative   ByteTotals `json:"cumulative"`
	Distribution struct {
		Today DistributionBucket `json:"today"`
		Month DistributionBucket `json:"month"`
	} `json:"distribution"`
	Heatmap HeatmapSummary `json:"heatmap"`
	Lists   struct {
		Providers []RankedEntity `json:"providers"`
		Groups    []RankedEntity `json:"groups"`
		Nodes     []RankedEntity `json:"nodes"`
	} `json:"lists"`
	UpdatedAt string `json:"updatedAt"`
}

// ClassifyChains resolves a mihomo connection chain into proxy/direct, groups, node, and provider.
func ClassifyChains(chains []string, topology *TrafficTopology) ClassifiedChain {
	directTarget := false
	meaningful := make([]string, 0, len(chains))
	for _, name := range chains {
		if name == "" {
			continue
		}
		if directTargets[name] {
			directTarget = true
		} else {
			meaningful = append(meaningful, name)
		}
	}
	if len(meaningful) == 0 {
		return ClassifiedChain{Kind: "direct", Groups: []string{}}
	}
	if topology == nil {
		kind := "proxy"
		if directTarget {
			kind = "direct"
		}
		return ClassifiedChain{Kind: kind, Groups: []string{}}
	}
	groups := []string{}
	node := ""
	for _, name := range meaningful {
		if topology.Groups[name] {
			groups = append(groups, name)
		} else if node == "" && (len(topology.Nodes) == 0 || topology.Nodes[name]) {
			node = name
		}
	}
	kind := "proxy"
	if directTarget && node == "" {
		kind = "direct"
	}
	provider := ""
	if node != "" && topology.Providers != nil {
		provider = topology.Providers[node]
	}
	return ClassifiedChain{Kind: kind, Groups: groups, Node: node, Provider: provider}
}

// LocalDateKey formats a Unix millisecond timestamp as local YYYY-MM-DD.
func LocalDateKey(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format("2006-01-02")
}

func startOfLocalDay(ms int64) time.Time {
	t := time.UnixMilli(ms).In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func startOfWeek(day time.Time) time.Time {
	offset := (int(day.Weekday()) + 6) % 7
	return day.AddDate(0, 0, -offset)
}

// TrafficStats maintains thread-safe cumulative, daily, and per-entity traffic statistics.
type TrafficStats struct {
	mu         sync.Mutex
	now        func() int64
	cumulative ByteTotals
	session    ByteTotals
	days       map[string]DayBucket
	groups     map[string]ByteTotals
	nodes      map[string]ByteTotals
	providers  map[string]ByteTotals
	updatedAt  string
}

// NewTrafficStats creates an empty TrafficStats tracker.
func NewTrafficStats(now func() int64) *TrafficStats {
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	return &TrafficStats{
		now:       now,
		days:      make(map[string]DayBucket),
		groups:    make(map[string]ByteTotals),
		nodes:     make(map[string]ByteTotals),
		providers: make(map[string]ByteTotals),
	}
}

// Cumulative returns a copy of cumulative upload/download totals.
func (s *TrafficStats) Cumulative() ByteTotals {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cumulative
}

// DayCount returns the number of stored daily buckets.
func (s *TrafficStats) DayCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.days)
}

// Load restores a persisted snapshot; returns false if version mismatches.
func (s *TrafficStats) Load(snap StatsSnapshot) bool {
	if snap.Version != StatsVersion {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cumulative = sanitizeTotals(snap.Cumulative)
	s.session = sanitizeTotals(snap.Session)
	s.days = make(map[string]DayBucket)
	for k, v := range snap.Days {
		if !dayKeyRe.MatchString(k) {
			continue
		}
		s.days[k] = DayBucket{
			Up:         clampPos(v.Up),
			Down:       clampPos(v.Down),
			ProxyUp:    clampPos(v.ProxyUp),
			ProxyDown:  clampPos(v.ProxyDown),
			DirectUp:   clampPos(v.DirectUp),
			DirectDown: clampPos(v.DirectDown),
		}
	}
	s.groups = sanitizeEntityMap(snap.Groups)
	s.nodes = sanitizeEntityMap(snap.Nodes)
	s.providers = sanitizeEntityMap(snap.Providers)
	s.updatedAt = snap.UpdatedAt
	s.pruneLocked(s.now())
	s.pruneEntitiesLocked()
	return true
}

// Snapshot returns a serializable copy of all traffic statistics.
func (s *TrafficStats) Snapshot() StatsSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	days := make(map[string]DayBucket, len(s.days))
	for k, v := range s.days {
		days[k] = v
	}
	return StatsSnapshot{
		Version:    StatsVersion,
		Cumulative: s.cumulative,
		Session:    s.session,
		Days:       days,
		Groups:     copyEntityMap(s.groups),
		Nodes:      copyEntityMap(s.nodes),
		Providers:  copyEntityMap(s.providers),
		UpdatedAt:  s.updatedAt,
	}
}

// ResetSession zeroes session totals when a new mihomo process starts.
func (s *TrafficStats) ResetSession() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session = ByteTotals{}
}

// AddSample applies one `/connections` sample and returns true if any traffic was recorded.
func (s *TrafficStats) AddSample(session ByteTotals, connections []ConnectionDelta, at int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at == 0 {
		at = s.now()
	}
	up := clampPos(session.Up)
	down := clampPos(session.Down)
	var delta ByteTotals
	if up < s.session.Up || down < s.session.Down {
		delta = ByteTotals{Up: up, Down: down}
	} else {
		delta = ByteTotals{Up: up - s.session.Up, Down: down - s.session.Down}
	}
	s.session = ByteTotals{Up: up, Down: down}

	hasConnDelta := false
	for _, c := range connections {
		if clampPos(c.Up) > 0 || clampPos(c.Down) > 0 {
			hasConnDelta = true
			break
		}
	}
	if delta.Up == 0 && delta.Down == 0 && !hasConnDelta {
		return false
	}

	s.cumulative.Up += delta.Up
	s.cumulative.Down += delta.Down
	key := LocalDateKey(at)
	day := s.days[key]
	day.Up += delta.Up
	day.Down += delta.Down
	for _, c := range connections {
		cu := clampPos(c.Up)
		cd := clampPos(c.Down)
		if cu == 0 && cd == 0 {
			continue
		}
		if c.Kind == "proxy" {
			day.ProxyUp += cu
			day.ProxyDown += cd
		} else {
			day.DirectUp += cu
			day.DirectDown += cd
		}
		for _, g := range c.Groups {
			addEntityTotals(s.groups, g, cu, cd)
		}
		addEntityTotals(s.nodes, c.Node, cu, cd)
		addEntityTotals(s.providers, c.Provider, cu, cd)
	}
	s.days[key] = day
	s.pruneLocked(at)
	s.pruneEntitiesLocked()
	s.updatedAt = time.UnixMilli(at).UTC().Format("2006-01-02T15:04:05.000Z")
	return true
}

// Summary computes overview distribution, 365-day heatmap, and top rankings.
func (s *TrafficStats) Summary() StatsSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := s.now()
	today := startOfLocalDay(at)
	todayKey := today.Format("2006-01-02")
	monthPrefix := todayKey[:7]
	todayDay := s.days[todayKey]
	yesterday := s.days[today.AddDate(0, 0, -1).Format("2006-01-02")]

	var month DayBucket
	for k, d := range s.days {
		if strings.HasPrefix(k, monthPrefix) {
			addDayBucket(&month, d)
		}
	}
	prevMonth := s.previousMonthToDateLocked(today)

	var out StatsSummary
	out.Cumulative = s.cumulative
	out.Distribution.Today = makeDistribution(todayDay, yesterday)
	out.Distribution.Month = makeDistribution(month, prevMonth)
	out.Heatmap = s.heatmapLocked(today)
	out.Lists.Providers = rankEntities(s.providers, TopLimit)
	out.Lists.Groups = rankEntities(s.groups, TopLimit)
	out.Lists.Nodes = rankEntities(s.nodes, TopLimit)
	out.UpdatedAt = s.updatedAt
	return out
}

func (s *TrafficStats) previousMonthToDateLocked(today time.Time) DayBucket {
	prevFirst := time.Date(today.Year(), today.Month()-1, 1, 0, 0, 0, 0, time.Local)
	prefix := prevFirst.Format("2006-01")
	lastDayPrev := time.Date(today.Year(), today.Month(), 0, 0, 0, 0, 0, time.Local).Day()
	limit := today.Day()
	if limit > lastDayPrev {
		limit = lastDayPrev
	}
	var res DayBucket
	for k, d := range s.days {
		if !strings.HasPrefix(k, prefix) || len(k) < 10 {
			continue
		}
		dayNum, err := strconv.Atoi(k[8:10])
		if err != nil || dayNum > limit {
			continue
		}
		addDayBucket(&res, d)
	}
	return res
}

func (s *TrafficStats) heatmapLocked(today time.Time) HeatmapSummary {
	windowStart := today.AddDate(0, 0, -(HeatmapDays - 1))
	gridStart := startOfWeek(windowStart)
	gridEnd := startOfWeek(today).AddDate(0, 0, 6)

	cells := []*HeatmapCell{}
	months := []HeatmapMonth{}
	weeks := 0
	prevMonth := time.Month(0)

	for ws := gridStart; !ws.After(gridEnd); ws = ws.AddDate(0, 0, 7) {
		week := weeks
		for i := 0; i < 7; i++ {
			d := ws.AddDate(0, 0, i)
			if d.Before(windowStart) || d.After(today) {
				cells = append(cells, nil)
			} else {
				key := d.Format("2006-01-02")
				day := s.days[key]
				cells = append(cells, &HeatmapCell{
					Date:        key,
					Up:          day.Up,
					Down:        day.Down,
					Total:       day.Up + day.Down,
					ProxyUp:     day.ProxyUp,
					ProxyDown:   day.ProxyDown,
					ProxyTotal:  day.ProxyUp + day.ProxyDown,
					DirectUp:    day.DirectUp,
					DirectDown:  day.DirectDown,
					DirectTotal: day.DirectUp + day.DirectDown,
				})
			}
			if i == 0 {
				m := d.Month()
				if m != prevMonth {
					months = append(months, HeatmapMonth{Label: fmt.Sprintf("%d月", int(m)), Week: week})
					prevMonth = m
				}
			}
		}
		weeks++
	}

	var allScope, proxyScope, directScope HeatmapScope
	for _, cell := range cells {
		if cell == nil {
			continue
		}
		allScope.Total += cell.Total
		if cell.Total > 0 {
			allScope.ActiveDays++
		}
		proxyScope.Total += cell.ProxyTotal
		if cell.ProxyTotal > 0 {
			proxyScope.ActiveDays++
		}
		directScope.Total += cell.DirectTotal
		if cell.DirectTotal > 0 {
			directScope.ActiveDays++
		}
	}
	return HeatmapSummary{
		Start:      windowStart.Format("2006-01-02"),
		End:        today.Format("2006-01-02"),
		Weeks:      weeks,
		Cells:      cells,
		Months:     months,
		Total:      allScope.Total,
		ActiveDays: allScope.ActiveDays,
		Scopes: map[string]HeatmapScope{
			"all":    allScope,
			"proxy":  proxyScope,
			"direct": directScope,
		},
	}
}

func (s *TrafficStats) pruneLocked(at int64) {
	cutoff := startOfLocalDay(at).AddDate(0, 0, -StatsRetentionDays).Format("2006-01-02")
	for k := range s.days {
		if k < cutoff {
			delete(s.days, k)
		}
	}
}

func (s *TrafficStats) pruneEntitiesLocked() {
	for _, m := range []map[string]ByteTotals{s.groups, s.nodes, s.providers} {
		if len(m) <= EntityLimit {
			continue
		}
		keep := make(map[string]bool, EntityLimit)
		for _, item := range rankEntities(m, EntityLimit) {
			keep[item.Name] = true
		}
		for name := range m {
			if !keep[name] {
				delete(m, name)
			}
		}
	}
}

func clampPos(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func sanitizeTotals(t ByteTotals) ByteTotals {
	return ByteTotals{Up: clampPos(t.Up), Down: clampPos(t.Down)}
}

func normalizeEntityName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return clampString(trimmed, entityNameLimit)
}

func sanitizeEntityMap(src map[string]ByteTotals) map[string]ByteTotals {
	out := make(map[string]ByteTotals)
	for k, v := range src {
		if name := normalizeEntityName(k); name != "" {
			out[name] = sanitizeTotals(v)
		}
	}
	return out
}

func copyEntityMap(src map[string]ByteTotals) map[string]ByteTotals {
	out := make(map[string]ByteTotals, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func addEntityTotals(m map[string]ByteTotals, rawName string, up, down int64) {
	name := normalizeEntityName(rawName)
	if name == "" {
		return
	}
	cur := m[name]
	cur.Up += up
	cur.Down += down
	m[name] = cur
}

func addDayBucket(dst *DayBucket, src DayBucket) {
	dst.Up += src.Up
	dst.Down += src.Down
	dst.ProxyUp += src.ProxyUp
	dst.ProxyDown += src.ProxyDown
	dst.DirectUp += src.DirectUp
	dst.DirectDown += src.DirectDown
}

func makeDistribution(day, prev DayBucket) DistributionBucket {
	return DistributionBucket{
		Up:       day.Up,
		Down:     day.Down,
		Proxy:    ByteTotals{Up: day.ProxyUp, Down: day.ProxyDown},
		Direct:   ByteTotals{Up: day.DirectUp, Down: day.DirectDown},
		Previous: ByteTotals{Up: prev.Up, Down: prev.Down},
	}
}

func rankEntities(m map[string]ByteTotals, limit int) []RankedEntity {
	items := make([]RankedEntity, 0, len(m))
	for name, totals := range m {
		items = append(items, RankedEntity{
			Name:  name,
			Up:    totals.Up,
			Down:  totals.Down,
			Total: totals.Up + totals.Down,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Total != items[j].Total {
			return items[i].Total > items[j].Total
		}
		return items[i].Name < items[j].Name
	})
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}
