package main

import (
	"context"
	"log"
	"sort"
	"sync"
	"time"
)

const topTalkerInterval = 30 * time.Second

type relayTraffic struct {
	mu            sync.Mutex
	frames, bytes uint64
}

func (t *relayTraffic) add(size int) {
	t.mu.Lock()
	t.frames++
	t.bytes += uint64(size)
	t.mu.Unlock()
}

func (t *relayTraffic) drain() (frames, bytes uint64) {
	t.mu.Lock()
	frames, bytes = t.frames, t.bytes
	t.frames, t.bytes = 0, 0
	t.mu.Unlock()
	return
}

type relayTalker struct {
	sessionID string
	in, out   relayTraffic
}

type talkerWindow struct {
	clientID, sessionID                    string
	inFrames, outFrames, inBytes, outBytes uint64
}

type topTalkers struct {
	mu     sync.Mutex
	active map[string]*relayTalker
}

func (t *topTalkers) add(clientID, sessionID string) *relayTalker {
	talker := &relayTalker{sessionID: sessionID}
	t.mu.Lock()
	t.active[clientID] = talker
	t.mu.Unlock()
	return talker
}

func (t *topTalkers) remove(clientID string) {
	t.mu.Lock()
	delete(t.active, clientID)
	t.mu.Unlock()
}

func (t *topTalkers) sample() []talkerWindow {
	t.mu.Lock()
	defer t.mu.Unlock()
	var windows []talkerWindow
	for id, talker := range t.active {
		window := talkerWindow{clientID: id, sessionID: talker.sessionID}
		window.inFrames, window.inBytes = talker.in.drain()
		window.outFrames, window.outBytes = talker.out.drain()
		if window.inFrames != 0 || window.outFrames != 0 {
			windows = append(windows, window)
		}
	}
	return windows
}

func busiestTalkers(windows []talkerWindow) []talkerWindow {
	const perRanking = 3
	scores := []func(talkerWindow) uint64{
		func(w talkerWindow) uint64 { return w.inFrames },
		func(w talkerWindow) uint64 { return w.inBytes },
		func(w talkerWindow) uint64 { return w.outFrames },
		func(w talkerWindow) uint64 { return w.outBytes },
	}
	seen := make(map[string]bool)
	var busiest []talkerWindow
	for _, score := range scores {
		sort.Slice(windows, func(i, j int) bool {
			left, right := score(windows[i]), score(windows[j])
			if left == right {
				return windows[i].clientID < windows[j].clientID
			}
			return left > right
		})
		for _, window := range windows[:min(perRanking, len(windows))] {
			if score(window) > 0 && !seen[window.clientID] {
				seen[window.clientID] = true
				busiest = append(busiest, window)
			}
		}
	}
	return busiest
}

func (t *topTalkers) run(ctx context.Context) {
	ticker := time.NewTicker(topTalkerInterval)
	defer ticker.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			windows := t.sample()
			now := time.Now()
			elapsed := now.Sub(last)
			last = now
			for _, w := range busiestTalkers(windows) {
				log.Printf("MI6 top talker: window_seconds=%.1f session=%q client=%q in_frames=%d in_payload_bytes=%d out_frames=%d out_payload_bytes=%d",
					elapsed.Seconds(), w.sessionID, w.clientID, w.inFrames, w.inBytes, w.outFrames, w.outBytes)
			}
		}
	}
}
