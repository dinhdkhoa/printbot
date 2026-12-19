package job

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("job not found")
	ErrExpired  = errors.New("job expired")
)

// Job represents a pending or printed print job in memory.
type Job struct {
	ID           string
	ChatID       int64
	UserID       int64
	PreviewMsgID int
	FileName     string
	PDFBytes     []byte
	CreatedAt    time.Time
	ExpiresAt    time.Time
	Printed      bool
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

// Create stores a new pending job and returns a copy of it.
func (s *Store) Create(chatID, userID int64, fileName string, pdfBytes []byte) (*Job, error) {
	id, err := newID()
	if err != nil {
		return nil, err
	}

	now := s.now()
	buf := make([]byte, len(pdfBytes))
	copy(buf, pdfBytes)

	j := &Job{
		ID:        id,
		ChatID:    chatID,
		UserID:    userID,
		FileName:  fileName,
		PDFBytes:  buf,
		CreatedAt: now,
		ExpiresAt: now.Add(s.ttl),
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

// Get retrieves a job by ID, returning ErrExpired if past ExpiresAt.
func (s *Store) Get(id string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	j, ok := s.jobs[id]
	if !ok {
		return nil, ErrNotFound
	}
	if now.After(j.ExpiresAt) {
		delete(s.jobs, id)
		return nil, ErrExpired
	}
	cp := *j
	return &cp, nil
}

// MarkPrinted marks a job as printed.
func (s *Store) MarkPrinted(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	j, ok := s.jobs[id]
	if !ok {
		return ErrNotFound
	}
	if now.After(j.ExpiresAt) {
		delete(s.jobs, id)
		return ErrExpired
	}
	j.Printed = true
	return nil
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
