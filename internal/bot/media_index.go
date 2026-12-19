package bot

import (
	"sort"
	"sync"
	"time"
)

const (
	defaultMediaTTL = time.Hour
	maxAlbumItems   = 10
)

type cachedMediaItem struct {
	messageID         int
	mediaGroupID      string
	fileID            string
	fileName          string
	mimeType          string
	isImage           bool
	isCompressedPhoto bool
	photoWidth        int
	photoHeight       int
	lowResHint        bool
	expiresAt         time.Time
}

type cachedAlbum struct {
	items     []cachedMediaItem
	expiresAt time.Time
}

type mediaIndex struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	byMsg   map[int]cachedMediaItem
	byGroup map[string]*cachedAlbum
}

func newMediaIndex(ttl time.Duration, nowFn func() time.Time) *mediaIndex {
	if ttl <= 0 {
		ttl = defaultMediaTTL
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &mediaIndex{
		ttl:     ttl,
		now:     nowFn,
		byMsg:   make(map[int]cachedMediaItem),
		byGroup: make(map[string]*cachedAlbum),
	}
}

func (idx *mediaIndex) setTTL(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	idx.mu.Lock()
	idx.ttl = ttl
	idx.mu.Unlock()
}

func (idx *mediaIndex) setClock(nowFn func() time.Time) {
	if nowFn == nil {
		return
	}
	idx.mu.Lock()
	idx.now = nowFn
	idx.mu.Unlock()
}

func itemFromInput(msgID int, mediaGroupID string, in printInput) cachedMediaItem {
	return cachedMediaItem{
		messageID:         msgID,
		mediaGroupID:      mediaGroupID,
		fileID:            in.fileID,
		fileName:          in.fileName,
		mimeType:          in.mimeType,
		isImage:           in.isImage,
		isCompressedPhoto: in.isCompressedPhoto,
		photoWidth:        in.photoWidth,
		photoHeight:       in.photoHeight,
		lowResHint:        in.isCompressedPhoto && isLowResPhoto(in.photoWidth, in.photoHeight, 0, 0),
	}
}

// record stores a lightweight media reference in memory without downloading any file bytes.
func (idx *mediaIndex) record(msg *Message, in printInput) cachedMediaItem {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	now := idx.now()
	idx.pruneLocked(now)

	item := itemFromInput(msg.MessageID, msg.MediaGroupID, in)
	item.expiresAt = now.Add(idx.ttl)

	if msg.MessageID != 0 {
		idx.byMsg[msg.MessageID] = item
	}

	if msg.MediaGroupID != "" {
		alb, ok := idx.byGroup[msg.MediaGroupID]
		if !ok {
			alb = &cachedAlbum{}
			idx.byGroup[msg.MediaGroupID] = alb
		}
		alb.expiresAt = item.expiresAt

		replaced := false
		for i, existing := range alb.items {
			if existing.messageID == item.messageID && item.messageID != 0 {
				alb.items[i] = item
				replaced = true
				break
			}
		}
		if !replaced && len(alb.items) < maxAlbumItems {
			alb.items = append(alb.items, item)
			sort.Slice(alb.items, func(i, j int) bool {
				return alb.items[i].messageID < alb.items[j].messageID
			})
		}
	}
	return item
}

func cloneItems(items []cachedMediaItem) []cachedMediaItem {
	out := make([]cachedMediaItem, len(items))
	copy(out, items)
	return out
}

func (idx *mediaIndex) getGroup(mediaGroupID string) []cachedMediaItem {
	if mediaGroupID == "" {
		return nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()

	now := idx.now()
	idx.pruneLocked(now)

	alb, ok := idx.byGroup[mediaGroupID]
	if !ok || len(alb.items) == 0 {
		return nil
	}
	return cloneItems(alb.items)
}

func (idx *mediaIndex) resolveReply(reply *Message) []cachedMediaItem {
	if reply == nil {
		return nil
	}
	idx.mu.Lock()
	now := idx.now()
	idx.pruneLocked(now)

	if item, ok := idx.byMsg[reply.MessageID]; ok {
		if item.mediaGroupID != "" {
			if alb, ok := idx.byGroup[item.mediaGroupID]; ok && len(alb.items) > 0 {
				out := cloneItems(alb.items)
				idx.mu.Unlock()
				return out
			}
		}
		idx.mu.Unlock()
		return []cachedMediaItem{item}
	}

	if reply.MediaGroupID != "" {
		if alb, ok := idx.byGroup[reply.MediaGroupID]; ok && len(alb.items) > 0 {
			out := cloneItems(alb.items)
			idx.mu.Unlock()
			return out
		}
	}
	idx.mu.Unlock()

	if in, ok := mediaFromMessage(reply); ok {
		return []cachedMediaItem{itemFromInput(reply.MessageID, reply.MediaGroupID, in)}
	}
	return nil
}

func (idx *mediaIndex) pruneLocked(now time.Time) {
	for msgID, item := range idx.byMsg {
		if now.After(item.expiresAt) {
			delete(idx.byMsg, msgID)
		}
	}
	for groupID, alb := range idx.byGroup {
		if now.After(alb.expiresAt) {
			delete(idx.byGroup, groupID)
		}
	}
}
