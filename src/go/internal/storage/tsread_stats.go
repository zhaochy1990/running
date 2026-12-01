package storage

import (
	"context"
	"sync"
)

type tsReadStatsKey struct{}

type TSReadStats struct {
	mu     sync.Mutex
	gets   int
	curves map[string]struct{}
}

func WithTSReadStats(ctx context.Context) (context.Context, *TSReadStats) {
	stats := &TSReadStats{curves: map[string]struct{}{}}
	return context.WithValue(ctx, tsReadStatsKey{}, stats), stats
}

func (s *TSReadStats) recordCurveRead(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	s.curves[key] = struct{}{}
}

func (s *TSReadStats) CurveReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets
}

func (s *TSReadStats) UniqueCurves() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.curves)
}
