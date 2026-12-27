package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Attempt records a notable attempted block hash (best share, accepted share, or block).
type Attempt struct {
	Hash        string    `json:"hash"`
	Diff        float64   `json:"diff"`
	NetworkDiff float64   `json:"network_diff"`
	Height      int64     `json:"height"`
	NonceHex    string    `json:"nonce_hex"`
	JobID       string    `json:"job_id"`
	IsBlock     bool      `json:"is_block"`
	FoundAt     time.Time `json:"found_at"`
}

// BlockSummary records completed mining work for a single Bitcoin block height.
type BlockSummary struct {
	Height       int64     `json:"height"`
	PrevHash     string    `json:"prev_hash"`     // Parent block hash (block Height-1)
	WinningHash  string    `json:"winning_hash"`  // Hash of block Height (from next job's prevHash)
	NextHeight   int64     `json:"next_height"`
	NBitsHex     string    `json:"nbits_hex"`
	NetworkDiff  float64   `json:"network_diff"`
	HashesTried  uint64    `json:"hashes_tried"`
	AvgHPS       float64   `json:"avg_hps"`
	JobCount     int       `json:"job_count"`
	DurationSec  float64   `json:"duration_sec"`
	BestDiff     float64   `json:"best_diff"`
	BestHash     string    `json:"best_hash"`
	BestNonceHex string    `json:"best_nonce_hex"`
	SharesFound  int       `json:"shares_found"`
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at"`
}

// Snapshot is a copy of the persisted lifetime miner statistics.
type Snapshot struct {
	TotalHashes     uint64         `json:"total_hashes"`
	TotalUptimeSec  float64        `json:"total_uptime_sec"`
	BestDiff        float64        `json:"best_diff"`
	BestHash        string         `json:"best_hash"`
	BestHeight      int64          `json:"best_height"`
	BestNonceHex    string         `json:"best_nonce_hex"`
	BestFoundAt     time.Time      `json:"best_found_at"`
	SharesSubmitted uint64         `json:"shares_submitted"`
	SharesAccepted  uint64         `json:"shares_accepted"`
	SharesRejected  uint64         `json:"shares_rejected"`
	BlocksFound     uint64         `json:"blocks_found"`
	BlocksAttempted uint64         `json:"blocks_attempted"`
	RecentBest      []Attempt      `json:"recent_best"`
	RecentBlocks    []BlockSummary `json:"recent_blocks"`
	UpdatedAt       time.Time      `json:"updated_at"`

	// Set from Telegram; zero means use the configured value.
	DutyCycle         int `json:"duty_cycle,omitempty"`
	ReportIntervalSec int `json:"report_interval_sec,omitempty"`
}

const (
	maxRecentBest   = 10
	maxRecentBlocks = 20
)

// Store persists miner statistics atomically to disk as JSON.
type Store struct {
	path string
	mu   sync.RWMutex
	data Snapshot
}

// Open loads existing statistics from path or initializes a fresh Store.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(b, &s.data); err != nil {
		return nil, err
	}
	return s, nil
}

// Snapshot returns a thread-safe copy of the persisted state.
func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.data
	if len(s.data.RecentBest) > 0 {
		cp.RecentBest = make([]Attempt, len(s.data.RecentBest))
		copy(cp.RecentBest, s.data.RecentBest)
	}
	if len(s.data.RecentBlocks) > 0 {
		cp.RecentBlocks = make([]BlockSummary, len(s.data.RecentBlocks))
		copy(cp.RecentBlocks, s.data.RecentBlocks)
	}
	return cp
}

// RecordBlockSummary stores a completed per-block mining summary in the ring buffer.
func (s *Store) RecordBlockSummary(bs BlockSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.BlocksAttempted++
	s.data.RecentBlocks = append([]BlockSummary{bs}, s.data.RecentBlocks...)
	if len(s.data.RecentBlocks) > maxRecentBlocks {
		s.data.RecentBlocks = s.data.RecentBlocks[:maxRecentBlocks]
	}
	s.data.UpdatedAt = time.Now().UTC()
}

// AddHashesAndUptime increments lifetime counters.
func (s *Store) AddHashesAndUptime(hashes uint64, uptimeDeltaSec float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.TotalHashes += hashes
	s.data.TotalUptimeSec += uptimeDeltaSec
	s.data.UpdatedAt = time.Now().UTC()
}

// RecordBest updates the all-time best share if att.Diff beats the stored record.
// Returns true if a new all-time best was set.
func (s *Store) RecordBest(att Attempt) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if att.Diff <= s.data.BestDiff {
		return false
	}
	s.data.BestDiff = att.Diff
	s.data.BestHash = att.Hash
	s.data.BestHeight = att.Height
	s.data.BestNonceHex = att.NonceHex
	s.data.BestFoundAt = att.FoundAt

	// Prepend to recent best ring buffer.
	s.data.RecentBest = append([]Attempt{att}, s.data.RecentBest...)
	if len(s.data.RecentBest) > maxRecentBest {
		s.data.RecentBest = s.data.RecentBest[:maxRecentBest]
	}
	s.data.UpdatedAt = time.Now().UTC()
	return true
}

// RecordSubmit increments share submission counters.
func (s *Store) RecordSubmit(isBlock bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.SharesSubmitted++
	if isBlock {
		s.data.BlocksFound++
	}
	s.data.UpdatedAt = time.Now().UTC()
}

// RecordShareResult increments accepted or rejected counters.
func (s *Store) RecordShareResult(accepted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if accepted {
		s.data.SharesAccepted++
	} else {
		s.data.SharesRejected++
	}
	s.data.UpdatedAt = time.Now().UTC()
}

// SetDutyCycle remembers a duty cycle chosen at runtime.
func (s *Store) SetDutyCycle(pct int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.DutyCycle = pct
}

// SetReportInterval remembers a digest interval chosen at runtime.
func (s *Store) SetReportInterval(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.ReportIntervalSec = int(d / time.Second)
}

// Save atomically writes the current snapshot to disk.
func (s *Store) Save() error {
	if s.path == "" {
		return nil
	}
	s.mu.RLock()
	cp := s.data
	cp.UpdatedAt = time.Now().UTC()
	s.mu.RUnlock()

	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
