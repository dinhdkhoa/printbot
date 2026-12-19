package job

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// Mode identifies the print layout mode for a job.
type Mode string

const (
	ModeA4    Mode = "a4"
	ModeLabel Mode = "label"
)

var (
	ErrNotFound = errors.New("job not found")
	ErrExpired  = errors.New("job expired")
)

// Job represents a pending or printed print job in memory.
type Job struct {
	ID            string
	ChatID        int64
	UserID        int64
	PreviewMsgID  int
	FileName      string
	Mode          Mode
	RawPDFBytes   []byte
	LabelPDFBytes []byte
	PDFBytes      []byte
	CreatedAt     time.Time
	ExpiresAt     time.Time
	Printed       bool
}

// Store keeps pending print jobs in memory with TTL expiration.
type Store struct {
	mu   sync.Mutex
	ttl  time.Duration
	now  func() time.Time
	jobs map[string]*Job
}

// NewStore creates an in-memory job store with the given pending TTL.
func NewStore(ttl time.Duration, nowFn func() time.Time) *Store {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Store{
		ttl:  ttl,
		now:  nowFn,
		jobs: make(map[string]*Job),
	}
}

// Create stores a new pending job in ModeA4 and returns a copy of it.
func (s *Store) Create(chatID, userID int64, fileName string, pdfBytes []byte) (*Job, error) {
	return s.CreateWithMode(chatID, userID, fileName, ModeA4, pdfBytes, nil)
}

// CreateWithMode stores a new pending job with its initial mode and optional precomputed label PDF.
func (s *Store) CreateWithMode(chatID, userID int64, fileName string, mode Mode, rawPDF, labelPDF []byte) (*Job, error) {
	id, err := newID()
	if err != nil {
		return nil, err
	}
	if mode != ModeLabel {
		mode = ModeA4
	}

	now := s.now()
	rawCopy := cloneBytes(rawPDF)
	labelCopy := cloneBytes(labelPDF)
	active := rawCopy
	if mode == ModeLabel && len(labelCopy) > 0 {
		active = labelCopy
	}

	j := &Job{
		ID:            id,
		ChatID:        chatID,
		UserID:        userID,
		FileName:      fileName,
		Mode:          mode,
		RawPDFBytes:   rawCopy,
		LabelPDFBytes: labelCopy,
		PDFBytes:      active,
		CreatedAt:     now,
		ExpiresAt:     now.Add(s.ttl),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	s.jobs[id] = j
	cp := *j
	return &cp, nil
}

// SetPreviewMsgID associates the Telegram preview message ID with a stored job.
func (s *Store) SetPreviewMsgID(id string, msgID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, ok := s.jobs[id]; ok {
		j.PreviewMsgID = msgID
	}
}

// SetMode updates the active layout mode and output PDF bytes for a job.
// When switching to ModeA4 with nil outputPDF, RawPDFBytes is restored.
// When switching to ModeLabel with non-empty outputPDF, it is also cached as LabelPDFBytes.
func (s *Store) SetMode(id string, mode Mode, outputPDF []byte) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.getActiveLocked(id, s.now())
	if err != nil {
		return nil, err
	}
	if mode != ModeLabel {
		mode = ModeA4
	}
	switch mode {
	case ModeLabel:
		if len(outputPDF) > 0 {
			outCopy := cloneBytes(outputPDF)
			j.LabelPDFBytes = outCopy
			j.PDFBytes = outCopy
		} else if len(j.LabelPDFBytes) > 0 {
			j.PDFBytes = j.LabelPDFBytes
		}
	case ModeA4:
		if len(outputPDF) > 0 {
			j.PDFBytes = cloneBytes(outputPDF)
		} else {
			j.PDFBytes = j.RawPDFBytes
		}
	}
	j.Mode = mode
	cp := *j
	return &cp, nil
}

// Get retrieves a job by ID, returning ErrExpired if past ExpiresAt.
func (s *Store) Get(id string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.getActiveLocked(id, s.now())
	if err != nil {
		return nil, err
	}
	cp := *j
	return &cp, nil
}

// MarkPrinted marks a job as printed.
func (s *Store) MarkPrinted(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.getActiveLocked(id, s.now())
	if err != nil {
		return err
	}
	j.Printed = true
	return nil
}

func (s *Store) getActiveLocked(id string, now time.Time) (*Job, error) {
	j, ok := s.jobs[id]
	if !ok {
		return nil, ErrNotFound
	}
	if now.After(j.ExpiresAt) {
		delete(s.jobs, id)
		return nil, ErrExpired
	}
	return j, nil
}

func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp
}

func (s *Store) pruneExpiredLocked(now time.Time) {
	for id, j := range s.jobs {
		if now.After(j.ExpiresAt) {
			delete(s.jobs, id)
		}
	}
}

func newID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
