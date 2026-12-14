package main

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"sync"
	"time"
)

type isolationMarker struct {
	IsolatedAt string `json:"isolated_at"`
	Channel    string `json:"channel,omitempty"`
	Reason     string `json:"reason"`
	EventID    string `json:"event_id,omitempty"`
	Hits       int    `json:"hits"`
}

type breaker struct {
	mu          sync.Mutex
	path        string
	channel     string
	window      time.Duration
	tripHits    int
	distinct    bool
	lastStatAt  time.Time
	statBackoff time.Duration

	hits []breakerHit
	open bool
}

type breakerHit struct {
	hash [32]byte
	at   time.Time
}

func newBreaker(path, channel string, tripHits int, distinct bool, window time.Duration) *breaker {
	if tripHits < 1 {
		tripHits = 1
	}
	if window <= 0 {
		window = 5 * time.Minute
	}
	return &breaker{
		path:        path,
		channel:     channel,
		window:      window,
		tripHits:    tripHits,
		distinct:    distinct,
		statBackoff: 5 * time.Second,
	}
}

func (b *breaker) blocked() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.open {
		return true
	}
	// One-way external quarantine check: if canaryprobe or an operator creates
	// CHANNEL.isolated while running, latch open without requiring a restart.
	if b.path != "" && time.Since(b.lastStatAt) >= b.statBackoff {
		b.lastStatAt = time.Now()
		if _, err := os.Stat(b.path); err == nil {
			b.open = true
			return true
		}
	}
	return false
}

func (b *breaker) hit(reason, eventID string, now time.Time) (bool, error) {
	if b == nil {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.open {
		return false, nil
	}
	window := b.window
	if window <= 0 {
		window = 5 * time.Minute
	}
	tripHits := b.tripHits
	if tripHits < 1 {
		tripHits = 1
	}

	// Prune stale hits outside the sliding window.
	cutoff := now.Add(-window)
	kept := b.hits[:0]
	for _, h := range b.hits {
		if !h.at.Before(cutoff) {
			kept = append(kept, h)
		}
	}
	b.hits = kept

	hash := sha256.Sum256([]byte(reason))
	if b.distinct {
		for _, h := range b.hits {
			if h.hash == hash {
				return false, nil
			}
		}
	}
	b.hits = append(b.hits, breakerHit{hash: hash, at: now})
	if len(b.hits) < tripHits {
		return false, nil
	}

	b.open = true
	if b.path == "" {
		return true, nil
	}
	payload, err := json.MarshalIndent(isolationMarker{
		IsolatedAt: now.UTC().Format(time.RFC3339),
		Channel:    b.channel,
		Reason:     reason,
		EventID:    eventID,
		Hits:       len(b.hits),
	}, "", "  ")
	if err != nil {
		return true, err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0600); err != nil {
		return true, err
	}
	if err := os.Rename(tmp, b.path); err != nil {
		_ = os.Remove(tmp)
		return true, err
	}
	return true, nil
}
