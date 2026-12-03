package traffic

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"soulstash/internal/domain"
	"soulstash/internal/platform/mongodb"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

const maxTrackedUniqueIPsPerHour = 5000

// Buffer aggregates unique IPs and per-endpoint request counts in RAM and flushes once per hour
// in a single MongoDB write, eliminating per-request / 5-second DB contention.
type Buffer struct {
	mu             sync.Mutex
	uniqueIPs      map[string]domain.TrafficLog
	endpointCounts map[string]int64
	totalRequests  int64
	windowStart    time.Time
	db             *mongo.Database
	logger         *slog.Logger
	stopCh         chan struct{}
	doneCh         chan struct{}
}

// NewBuffer instantiates a thread-safe hourly traffic aggregator.
func NewBuffer(db *mongo.Database, logger *slog.Logger) *Buffer {
	b := &Buffer{
		uniqueIPs:      make(map[string]domain.TrafficLog),
		endpointCounts: make(map[string]int64),
		windowStart:    time.Now().UTC(),
		db:             db,
		logger:         logger,
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}

	go b.startFlushWorker()
	return b
}

// Push records the request counter and unique IP in RAM only (no DB calls).
func (b *Buffer) Push(log domain.TrafficLog) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.totalRequests++
	epKey := log.Method + " " + log.Path
	b.endpointCounts[epKey]++

	if log.IP != "" {
		if _, exists := b.uniqueIPs[log.IP]; !exists && len(b.uniqueIPs) < maxTrackedUniqueIPsPerHour {
			enrichGeo(&log)
			b.uniqueIPs[log.IP] = log
		}
	}
}

func (b *Buffer) startFlushWorker() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	defer close(b.doneCh)

	for {
		select {
		case <-ticker.C:
			b.Flush()
		case <-b.stopCh:
			b.Flush()
			return
		}
	}
}

// Flush writes a single hourly summary document (unique IPs + endpoint counts) to MongoDB.
func (b *Buffer) Flush() {
	b.mu.Lock()
	if b.totalRequests == 0 && len(b.uniqueIPs) == 0 {
		b.windowStart = time.Now().UTC()
		b.mu.Unlock()
		return
	}
	ips := make([]domain.TrafficLog, 0, len(b.uniqueIPs))
	for _, entry := range b.uniqueIPs {
		ips = append(ips, entry)
	}
	counts := b.endpointCounts
	total := b.totalRequests
	winStart := b.windowStart
	winEnd := time.Now().UTC()

	b.uniqueIPs = make(map[string]domain.TrafficLog)
	b.endpointCounts = make(map[string]int64)
	b.totalRequests = 0
	b.windowStart = winEnd
	b.mu.Unlock()

	if b.db == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	summary := map[string]any{
		"type":           "hourly_summary",
		"windowStart":    winStart,
		"windowEnd":      winEnd,
		"createdAt":      winEnd,
		"totalRequests":  total,
		"uniqueIpCount":  len(ips),
		"uniqueIps":      ips,
		"endpointCounts": counts,
	}

	coll := b.db.Collection(mongodb.CollectionTrafficLogs)
	if _, err := coll.InsertOne(ctx, summary); err != nil {
		if b.logger != nil {
			b.logger.Error("Failed to flush hourly traffic summary to MongoDB", slog.String("error", err.Error()))
		}
		return
	}

	if b.logger != nil {
		b.logger.Info("[Traffic] Flushed hourly summary to MongoDB",
			slog.Int64("totalRequests", total),
			slog.Int("uniqueIPs", len(ips)),
		)
	}
}

// Close gracefully flushes the current window and waits for worker to finish.
func (b *Buffer) Close() {
	close(b.stopCh)
	<-b.doneCh
}

func enrichGeo(log *domain.TrafficLog) {
	ip := log.IP
	if ip == "127.0.0.1" || ip == "::1" || strings.HasPrefix(ip, "192.168.") || strings.HasPrefix(ip, "10.") {
		log.Country = "Local"
		log.City = "Localhost"
	} else if log.Country == "" {
		log.Country = "Unknown"
		log.City = "Unknown"
	}
}
