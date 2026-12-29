package clash

import (
	"sync"
	"time"
)

// ProgressStep represents one phase in a multi-step preparation plan.
type ProgressStep struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	State string `json:"state"`
}

// PreparationSnapshot is the JSON payload returned by GET /api/preparation and embedded in status.
type PreparationSnapshot struct {
	Active     bool           `json:"active"`
	Label      string         `json:"label"`
	Message    string         `json:"message"`
	Error      string         `json:"error"`
	Steps      []ProgressStep `json:"steps"`
	Index      int            `json:"index"`
	Received   int64          `json:"received"`
	BytesTotal int64          `json:"bytesTotal"`
	StartedAt  int64          `json:"startedAt"`
	EndedAt    int64          `json:"endedAt"`
	ElapsedMs  int64          `json:"elapsedMs"`
}

// PreparationProgress tracks forward-only multi-step operation progress safely across goroutines.
type PreparationProgress struct {
	mu    sync.Mutex
	now   func() int64
	state PreparationSnapshot
}

// NewPreparationProgress creates an idle PreparationProgress.
func NewPreparationProgress(now func() int64) *PreparationProgress {
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	return &PreparationProgress{
		now:   now,
		state: emptyProgress(),
	}
}

func emptyProgress() PreparationSnapshot {
	return PreparationSnapshot{
		Steps: []ProgressStep{},
		Index: -1,
	}
}

// Active reports whether a preparation plan is currently in progress.
func (p *PreparationProgress) Active() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Active
}

// Start initializes a new preparation plan.
func (p *PreparationProgress) Start(label string, steps []ProgressStep) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if label == "" {
		label = "准备中"
	}
	if len(label) > 80 {
		label = label[:80]
	}
	list := make([]ProgressStep, 0, len(steps))
	for _, s := range steps {
		if s.Key == "" {
			continue
		}
		lbl := s.Label
		if lbl == "" {
			lbl = s.Key
		}
		list = append(list, ProgressStep{Key: s.Key, Label: lbl, State: "pending"})
	}
	msg := ""
	if len(list) > 0 {
		msg = list[0].Label
	}
	p.state = PreparationSnapshot{
		Active:    true,
		Label:     label,
		Message:   msg,
		Steps:     list,
		Index:     -1,
		StartedAt: p.now(),
	}
}

// Has reports whether the active plan contains a step with key.
func (p *PreparationProgress) Has(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.state.Steps {
		if s.Key == key {
			return true
		}
	}
	return false
}

// Step advances the active plan to key and updates the status message.
func (p *PreparationProgress) Step(key, message string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Active {
		return false
	}
	idx := -1
	for i, s := range p.state.Steps {
		if s.Key == key {
			idx = i
			break
		}
	}
	if idx < 0 || idx < p.state.Index {
		if message != "" {
			p.state.Message = clampString(message, 200)
		}
		return false
	}
	for i := range p.state.Steps {
		if i < idx && p.state.Steps[i].State != "done" {
			p.state.Steps[i].State = "done"
		} else if i == idx {
			p.state.Steps[i].State = "active"
		}
	}
	p.state.Index = idx
	if message == "" {
		message = p.state.Steps[idx].Label
	}
	p.state.Message = clampString(message, 200)
	p.state.Received = 0
	p.state.BytesTotal = 0
	return true
}

// Detail updates the current step's detail message without advancing steps.
func (p *PreparationProgress) Detail(message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Active || message == "" {
		return
	}
	p.state.Message = clampString(message, 200)
}

// Bytes records byte-level progress for the current step.
func (p *PreparationProgress) Bytes(received, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Active {
		return
	}
	if received < 0 {
		received = 0
	}
	if total < 0 {
		total = 0
	}
	p.state.Received = received
	p.state.BytesTotal = total
}

// Done marks the active plan completed.
func (p *PreparationProgress) Done() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Active {
		return
	}
	p.state.Active = false
	for i := range p.state.Steps {
		if p.state.Steps[i].State == "active" {
			p.state.Steps[i].State = "done"
		}
	}
	p.state.Message = ""
	p.state.Received = 0
	p.state.BytesTotal = 0
	p.state.EndedAt = p.now()
}

// Fail marks the active plan failed with message.
func (p *PreparationProgress) Fail(message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Active {
		return
	}
	if message == "" {
		message = "操作失败"
	}
	text := clampString(message, 300)
	p.state.Active = false
	for i := range p.state.Steps {
		if p.state.Steps[i].State == "active" {
			p.state.Steps[i].State = "error"
		}
	}
	p.state.Message = text
	p.state.Error = text
	p.state.Received = 0
	p.state.BytesTotal = 0
	p.state.EndedAt = p.now()
}

// Snapshot returns a safe copy of the current progress state.
func (p *PreparationProgress) Snapshot() PreparationSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	snap := p.state
	steps := make([]ProgressStep, len(p.state.Steps))
	copy(steps, p.state.Steps)
	snap.Steps = steps
	end := snap.EndedAt
	if end == 0 {
		if snap.Active {
			end = p.now()
		} else {
			end = snap.StartedAt
		}
	}
	if snap.StartedAt > 0 && end > snap.StartedAt {
		snap.ElapsedMs = end - snap.StartedAt
	}
	return snap
}

func clampString(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}
