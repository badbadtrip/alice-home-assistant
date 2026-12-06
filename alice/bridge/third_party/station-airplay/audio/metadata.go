// Alice patch: in-memory AirPlay track metadata, progress, sender name and bounded cover art.
package audio

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"sync"
)

const maxCoverBytes = 1024 * 1024

type Metadata struct {
	Title      string
	Artist     string
	Album      string
	Sender     string
	CoverType  string
	CoverHash  string
	PositionMS int64
	DurationMS int64
}

type metadataStore struct {
	mu    sync.RWMutex
	meta  Metadata
	cover []byte
}

func (p *Player) SetSender(sender string) {
	sender = strings.TrimSpace(sender)
	if sender == "" {
		return
	}
	p.metadata.mu.Lock()
	defer p.metadata.mu.Unlock()
	if p.metadata.meta.Sender != "" && p.metadata.meta.Sender != sender {
		p.metadata.meta = Metadata{Sender: sender}
		p.metadata.cover = nil
		return
	}
	p.metadata.meta.Sender = sender
}

func (p *Player) SetTrackInfo(title, artist, album string) {
	p.metadata.mu.Lock()
	defer p.metadata.mu.Unlock()
	p.metadata.meta.Title = strings.TrimSpace(title)
	p.metadata.meta.Artist = strings.TrimSpace(artist)
	p.metadata.meta.Album = strings.TrimSpace(album)
}

func (p *Player) SetCover(contentType string, data []byte) {
	if len(data) == 0 || len(data) > maxCoverBytes {
		return
	}
	sum := sha1.Sum(data)
	p.metadata.mu.Lock()
	defer p.metadata.mu.Unlock()
	p.metadata.cover = bytes.Clone(data)
	p.metadata.meta.CoverType = strings.TrimSpace(contentType)
	p.metadata.meta.CoverHash = hex.EncodeToString(sum[:8])
}

func (p *Player) SetProgress(positionMS, durationMS int64) {
	if positionMS < 0 {
		positionMS = 0
	}
	if durationMS < 0 {
		durationMS = 0
	}
	p.metadata.mu.Lock()
	defer p.metadata.mu.Unlock()
	p.metadata.meta.PositionMS = positionMS
	p.metadata.meta.DurationMS = durationMS
}

func (p *Player) Metadata() Metadata {
	p.metadata.mu.RLock()
	defer p.metadata.mu.RUnlock()
	return p.metadata.meta
}

func (p *Player) Cover() (string, []byte) {
	p.metadata.mu.RLock()
	defer p.metadata.mu.RUnlock()
	if len(p.metadata.cover) == 0 {
		return "", nil
	}
	return p.metadata.meta.CoverType, bytes.Clone(p.metadata.cover)
}
