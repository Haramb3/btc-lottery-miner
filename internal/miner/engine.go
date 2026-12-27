package miner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"btc-lottery-miner/internal/btc"
	"btc-lottery-miner/internal/state"
	"btc-lottery-miner/internal/stratum"
)

// EventHandler receives mining events (new best share, pool share, block found, block completed).
type EventHandler interface {
	OnBestShare(att state.Attempt, isAllTimeBest bool)
	OnShareFound(sub stratum.ShareSubmission)
	OnBlockComplete(summary state.BlockSummary)
}

// blockTracker collects exact mining metrics for a single Bitcoin block (keyed by prevHash).
type blockTracker struct {
	prevHash        [32]byte
	prevHashDisplay string
	height          int64
	nbitsHex        string
	networkDiff     float64
	startedAt       time.Time

	hashes   atomic.Uint64
	jobCount atomic.Int64
	shares   atomic.Int64
	bestTop  atomic.Uint64

	bestMu sync.Mutex
	best   state.Attempt

	inFlight sync.WaitGroup
}

func newBlockTracker(job stratum.Job) *blockTracker {
	bt := &blockTracker{
		prevHash:        job.PrevHash,
		prevHashDisplay: btc.DisplayHash(job.PrevHash),
		height:          job.Height,
		nbitsHex:        fmt.Sprintf("%08x", job.NBits),
		networkDiff:     job.NetworkDiff,
		startedAt:       time.Now().UTC(),
	}
	bt.jobCount.Store(1)
	bt.bestTop.Store(math.MaxUint64)
	return bt
}

func (bt *blockTracker) recordBest(att state.Attempt, rawHash [32]byte) {
	bt.bestMu.Lock()
	if att.Diff > bt.best.Diff {
		bt.best = att
		top := uint64(rawHash[31])<<56 |
			uint64(rawHash[30])<<48 |
			uint64(rawHash[29])<<40 |
			uint64(rawHash[28])<<32 |
			uint64(rawHash[27])<<24 |
			uint64(rawHash[26])<<16 |
			uint64(rawHash[25])<<8 |
			uint64(rawHash[24])
		bt.bestTop.Store(top)
	}
	bt.bestMu.Unlock()
}

func (bt *blockTracker) snapshot(winningHash string, nextHeight int64, endedAt time.Time) state.BlockSummary {
	hashes := bt.hashes.Load()
	dur := endedAt.Sub(bt.startedAt)
	durSec := dur.Seconds()
	var avgHPS float64
	if durSec > 0 {
		avgHPS = float64(hashes) / durSec
	}
	bt.bestMu.Lock()
	best := bt.best
	bt.bestMu.Unlock()
	return state.BlockSummary{
		Height:       bt.height,
		PrevHash:     bt.prevHashDisplay,
		WinningHash:  winningHash,
		NextHeight:   nextHeight,
		NBitsHex:     bt.nbitsHex,
		NetworkDiff:  bt.networkDiff,
		HashesTried:  hashes,
		AvgHPS:       avgHPS,
		JobCount:     int(bt.jobCount.Load()),
		DurationSec:  durSec,
		BestDiff:     best.Diff,
		BestHash:     best.Hash,
		BestNonceHex: best.NonceHex,
		SharesFound:  int(bt.shares.Load()),
		StartedAt:    bt.startedAt,
		EndedAt:      endedAt,
	}
}

// CurrentBlockStats holds live metrics for the block currently being mined.
type CurrentBlockStats struct {
	Height      int64
	PrevHash    string
	NBitsHex    string
	NetworkDiff float64
	HashesTried uint64
	JobCount    int
	SharesFound int
	Elapsed     time.Duration
	BestDiff    float64
	BestHash    string
}

// Stats is a point-in-time snapshot of live mining status.
type Stats struct {
	Paused        bool
	Threads       int
	DutyCycle     int
	HashrateHPS   float64
	SessionHashes uint64
	SessionBest   state.Attempt
	LastAttempt   state.Attempt
	CurrentBlock  CurrentBlockStats
	CurrentJobID  string
	CurrentHeight int64
	NetworkDiff   float64
	PoolDiff      float64
	SessionUptime time.Duration
	OfflineMode   bool
	HasActiveJob  bool
}

// Engine runs multi-worker idle Bitcoin SHA-256d mining against Stratum jobs.
type Engine struct {
	threads     int
	dutyCycle   atomic.Int32
	paused      atomic.Bool
	blocked     atomic.Bool // set while the pool job fails payout verification
	offlineMode bool

	handler EventHandler

	jobMu     sync.RWMutex
	job       *stratum.Job
	curBlock  *blockTracker
	jobSeq    atomic.Uint64
	poolDiff  float64
	shareTgt  [32]byte
	shareTop  uint64
	startTime time.Time

	en2Counter atomic.Uint64

	// Hashrate & totals
	sessionHashes atomic.Uint64
	rateMu        sync.Mutex
	lastRateAt    time.Time
	lastRateHash  uint64
	currentHPS    float64

	bestMu         sync.RWMutex
	sessionBest    state.Attempt
	sessionBestBE  [32]byte
	sessionBestTop uint64

	lastSampleMu sync.RWMutex
	lastSample   state.Attempt
}

// NewEngine creates a mining engine configured with worker count, initial duty cycle (1-100),
// and an optional event handler.
func NewEngine(threads, dutyCycle int, offlineMode bool, handler EventHandler) *Engine {
	if threads < 1 {
		threads = 1
	}
	if dutyCycle < 1 {
		dutyCycle = 1
	}
	if dutyCycle > 100 {
		dutyCycle = 100
	}

	e := &Engine{
		threads:     threads,
		offlineMode: offlineMode,
		handler:     handler,
		poolDiff:    1.0,
		startTime:   time.Now(),
		lastRateAt:  time.Now(),
	}
	e.dutyCycle.Store(int32(dutyCycle))

	// Initialize session best target to max uint256 so the very first hash sets a baseline.
	for i := range e.sessionBestBE {
		e.sessionBestBE[i] = 0xff
	}
	e.sessionBestTop = math.MaxUint64

	e.setShareDiffLocked(1.0)

	// Randomize starting extranonce2 so restarts cover fresh nonce space.
	var seed [8]byte
	if _, err := rand.Read(seed[:]); err == nil {
		e.en2Counter.Store(binary.LittleEndian.Uint64(seed[:]))
	}
	return e
}

// SetJob installs a new Stratum job, updates per-block tracking, and notifies
// OnBlockComplete whenever the network advances to a new prevHash.
func (e *Engine) SetJob(job stratum.Job) {
	cp := job
	now := time.Now().UTC()

	var finished *blockTracker
	var winningHash string

	e.jobMu.Lock()
	e.job = &cp
	if e.curBlock == nil {
		e.curBlock = newBlockTracker(cp)
	} else if e.curBlock.prevHash == cp.PrevHash {
		e.curBlock.jobCount.Add(1)
		if e.curBlock.height <= 0 && cp.Height > 0 {
			e.curBlock.height = cp.Height
		}
	} else {
		finished = e.curBlock
		winningHash = btc.DisplayHash(cp.PrevHash)
		e.curBlock = newBlockTracker(cp)
	}
	e.jobMu.Unlock()

	e.jobSeq.Add(1)

	if finished != nil && e.handler != nil {
		nextHeight := cp.Height
		go func() {
			finished.inFlight.Wait()
			summary := finished.snapshot(winningHash, nextHeight, now)
			e.handler.OnBlockComplete(summary)
		}()
	}
}

// SetPoolDifficulty updates the target difficulty required for pool share submission.
func (e *Engine) SetPoolDifficulty(diff float64) {
	if diff <= 0 {
		return
	}
	e.jobMu.Lock()
	e.setShareDiffLocked(diff)
	e.jobMu.Unlock()
}

func (e *Engine) setShareDiffLocked(diff float64) {
	e.poolDiff = diff
	t := btc.DiffToTarget(diff)
	e.shareTgt = btc.TargetToBytesBE(t)
	e.shareTop = binary.BigEndian.Uint64(e.shareTgt[0:8])
}

// SetPaused pauses or resumes all mining worker loops.
func (e *Engine) SetPaused(paused bool) {
	e.paused.Store(paused)
}

// SetBlocked stops hashing independently of the user's pause setting.
func (e *Engine) SetBlocked(v bool) { e.blocked.Store(v) }

// IsPaused reports whether mining is currently paused.
func (e *Engine) IsPaused() bool {
	return e.paused.Load()
}

// SetDutyCycle updates CPU duty cycle (1-100%) dynamically.
func (e *Engine) SetDutyCycle(pct int) int {
	if pct < 1 {
		pct = 1
	}
	if pct > 100 {
		pct = 100
	}
	e.dutyCycle.Store(int32(pct))
	return pct
}

// DutyCycle returns the active duty cycle percentage.
func (e *Engine) DutyCycle() int {
	return int(e.dutyCycle.Load())
}

// Stats returns a live snapshot of engine metrics.
func (e *Engine) Stats() Stats {
	now := time.Now()
	total := e.sessionHashes.Load()

	e.rateMu.Lock()
	dt := now.Sub(e.lastRateAt).Seconds()
	if dt >= 1.0 {
		e.currentHPS = float64(total-e.lastRateHash) / dt
		e.lastRateHash = total
		e.lastRateAt = now
	}
	hps := e.currentHPS
	if hps == 0 && total > 0 && now.Sub(e.startTime).Seconds() > 0 {
		hps = float64(total) / now.Sub(e.startTime).Seconds()
	}
	if e.paused.Load() {
		hps = 0
	}
	e.rateMu.Unlock()

	e.jobMu.RLock()
	hasJob := e.job != nil
	var jobID string
	var height int64
	var netDiff float64
	if e.job != nil {
		jobID = e.job.ID
		height = e.job.Height
		netDiff = e.job.NetworkDiff
	}
	pDiff := e.poolDiff
	bt := e.curBlock
	e.jobMu.RUnlock()

	var curBlk CurrentBlockStats
	if bt != nil {
		bt.bestMu.Lock()
		bBest := bt.best
		bt.bestMu.Unlock()
		curBlk = CurrentBlockStats{
			Height:      bt.height,
			PrevHash:    bt.prevHashDisplay,
			NBitsHex:    bt.nbitsHex,
			NetworkDiff: bt.networkDiff,
			HashesTried: bt.hashes.Load(),
			JobCount:    int(bt.jobCount.Load()),
			SharesFound: int(bt.shares.Load()),
			Elapsed:     now.Sub(bt.startedAt),
			BestDiff:    bBest.Diff,
			BestHash:    bBest.Hash,
		}
	}

	e.bestMu.RLock()
	best := e.sessionBest
	e.bestMu.RUnlock()

	e.lastSampleMu.RLock()
	last := e.lastSample
	e.lastSampleMu.RUnlock()

	return Stats{
		Paused:        e.paused.Load(),
		Threads:       e.threads,
		DutyCycle:     int(e.dutyCycle.Load()),
		HashrateHPS:   hps,
		SessionHashes: total,
		SessionBest:   best,
		LastAttempt:   last,
		CurrentBlock:  curBlk,
		CurrentJobID:  jobID,
		CurrentHeight: height,
		NetworkDiff:   netDiff,
		PoolDiff:      pDiff,
		SessionUptime: now.Sub(e.startTime),
		OfflineMode:   e.offlineMode,
		HasActiveJob:  hasJob,
	}
}

// Run starts all worker goroutines and blocks until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < e.threads; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			e.workerLoop(ctx, workerID)
		}(i)
	}
	wg.Wait()
}

func (e *Engine) workerLoop(ctx context.Context, workerID int) {
	const batchSize uint32 = 16384

	var activeSeq uint64
	var activeJob *stratum.Job
	var hdr [80]byte
	var en2Bytes []byte
	var en2Hex string
	var coinbase []byte
	var nonce uint32
	var blockTop uint64
	var shareTgt [32]byte
	var shareTop uint64

	for {
		if ctx.Err() != nil {
			return
		}
		if e.paused.Load() || e.blocked.Load() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}

		curSeq := e.jobSeq.Load()
		if curSeq == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}

		// Reload job or roll extranonce2 when nonce space wraps.
		var activeBT *blockTracker
		if activeJob == nil || curSeq != activeSeq || nonce == 0 && len(en2Bytes) > 0 && activeSeq == curSeq {
			e.jobMu.RLock()
			if e.job != nil {
				cp := *e.job
				activeJob = &cp
				shareTgt = e.shareTgt
				shareTop = e.shareTop
				activeBT = e.curBlock
				if activeBT != nil {
					activeBT.inFlight.Add(1)
				}
			}
			e.jobMu.RUnlock()

			if activeJob == nil {
				continue
			}
			activeSeq = curSeq

			// Build unique extranonce2 for this worker batch.
			en2Val := e.en2Counter.Add(1)
			en2Bytes = make([]byte, activeJob.Extranonce2Size)
			for i := 0; i < len(en2Bytes) && i < 8; i++ {
				en2Bytes[i] = byte(en2Val >> (8 * i))
			}
			en2Hex = hex.EncodeToString(en2Bytes)

			// Build coinbase & merkle root.
			coinbase = coinbase[:0]
			coinbase = append(coinbase, activeJob.CoinB1...)
			coinbase = append(coinbase, activeJob.Extranonce1...)
			coinbase = append(coinbase, en2Bytes...)
			coinbase = append(coinbase, activeJob.CoinB2...)
			merkle := btc.MerkleRoot(coinbase, activeJob.MerkleBranches)

			hdr = btc.BuildHeader(activeJob.Version, activeJob.PrevHash, merkle, activeJob.NTime, activeJob.NBits, 0)
			blockTop = binary.BigEndian.Uint64(activeJob.BlockTargetBE[0:8])
			// Start each worker on a slightly offset nonce.
			nonce = uint32(workerID) * 0x01000000
		} else {
			// Refresh share target and pin current blockTracker if it matches activeJob.
			e.jobMu.RLock()
			shareTgt = e.shareTgt
			shareTop = e.shareTop
			if e.curBlock != nil && activeJob != nil && e.curBlock.prevHash == activeJob.PrevHash {
				activeBT = e.curBlock
				activeBT.inFlight.Add(1)
			}
			e.jobMu.RUnlock()
		}

		e.bestMu.RLock()
		bestTop := e.sessionBestTop
		e.bestMu.RUnlock()
		var blockBestTop uint64 = math.MaxUint64
		if activeBT != nil {
			blockBestTop = activeBT.bestTop.Load()
		}

		batchStart := time.Now()
		var firstHash, lastHash [32]byte
		var hashesDone uint32

		for i := uint32(0); i < batchSize; i++ {
			binary.LittleEndian.PutUint32(hdr[76:80], nonce)
			firstHash = sha256.Sum256(hdr[:])
			lastHash = sha256.Sum256(firstHash[:])
			hashesDone++

			// Fast big-endian top-64-bit pre-filter (zero allocations).
			top := uint64(lastHash[31])<<56 |
				uint64(lastHash[30])<<48 |
				uint64(lastHash[29])<<40 |
				uint64(lastHash[28])<<32 |
				uint64(lastHash[27])<<24 |
				uint64(lastHash[26])<<16 |
				uint64(lastHash[25])<<8 |
				uint64(lastHash[24])

			if top <= bestTop || top <= blockBestTop || top <= shareTop || top <= blockTop {
				e.evaluateCandidate(activeJob, activeBT, en2Hex, nonce, lastHash, shareTgt)
				e.bestMu.RLock()
				bestTop = e.sessionBestTop
				e.bestMu.RUnlock()
				if activeBT != nil {
					blockBestTop = activeBT.bestTop.Load()
				}
			}

			nonce++
			if nonce == 0 {
				break
			}
		}

		e.sessionHashes.Add(uint64(hashesDone))
		if activeBT != nil {
			activeBT.hashes.Add(uint64(hashesDone))
			activeBT.inFlight.Done()
		}

		// Record latest sample attempted block hash from worker 0 (or any worker if only 1).
		if workerID == 0 {
			lastNonce := nonce - 1
			sample := state.Attempt{
				Hash:        btc.DisplayHash(lastHash),
				Diff:        btc.HashDifficulty(lastHash),
				NetworkDiff: activeJob.NetworkDiff,
				Height:      activeJob.Height,
				NonceHex:    fmt.Sprintf("%08x", lastNonce),
				JobID:       activeJob.ID,
				FoundAt:     time.Now().UTC(),
			}
			e.lastSampleMu.Lock()
			e.lastSample = sample
			e.lastSampleMu.Unlock()
		}

		// Apply idle CPU duty-cycle throttling.
		duty := int(e.dutyCycle.Load())
		if duty < 100 {
			workDur := time.Since(batchStart)
			if workDur < time.Millisecond {
				workDur = time.Millisecond
			}
			sleepDur := time.Duration(float64(workDur) * float64(100-duty) / float64(duty))
			if sleepDur > 500*time.Millisecond {
				sleepDur = 500 * time.Millisecond
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(sleepDur):
			}
		} else {
			// Check for job update or cancel without blocking.
			select {
			case <-ctx.Done():
				return
			default:
			}
		}
	}
}

func (e *Engine) evaluateCandidate(job *stratum.Job, bt *blockTracker, en2Hex string, nonce uint32, hash [32]byte, shareTgt [32]byte) {
	isBlock := btc.MeetsTarget(hash, job.BlockTargetBE)
	isShare := isBlock || btc.MeetsTarget(hash, shareTgt)

	e.bestMu.RLock()
	beatsSession := btc.MeetsTarget(hash, e.sessionBestBE)
	e.bestMu.RUnlock()

	var beatsBlock bool
	if bt != nil {
		top := uint64(hash[31])<<56 |
			uint64(hash[30])<<48 |
			uint64(hash[29])<<40 |
			uint64(hash[28])<<32 |
			uint64(hash[27])<<24 |
			uint64(hash[26])<<16 |
			uint64(hash[25])<<8 |
			uint64(hash[24])
		beatsBlock = top <= bt.bestTop.Load()
	}

	if !isBlock && !isShare && !beatsSession && !beatsBlock {
		return
	}

	diff := btc.HashDifficulty(hash)
	display := btc.DisplayHash(hash)
	nonceHex := fmt.Sprintf("%08x", nonce)
	ntimeHex := fmt.Sprintf("%08x", job.NTime)

	att := state.Attempt{
		Hash:        display,
		Diff:        diff,
		NetworkDiff: job.NetworkDiff,
		Height:      job.Height,
		NonceHex:    nonceHex,
		JobID:       job.ID,
		IsBlock:     isBlock,
		FoundAt:     time.Now().UTC(),
	}

	if bt != nil {
		if beatsBlock {
			bt.recordBest(att, hash)
		}
		if isShare {
			bt.shares.Add(1)
		}
	}

	newBest := false
	e.bestMu.Lock()
	if diff > e.sessionBest.Diff {
		e.sessionBest = att
		// Store hash as big-endian target bytes for future comparisons.
		for i := 0; i < 32; i++ {
			e.sessionBestBE[i] = hash[31-i]
		}
		e.sessionBestTop = binary.BigEndian.Uint64(e.sessionBestBE[0:8])
		newBest = true
	}
	e.bestMu.Unlock()

	if e.handler != nil {
		if newBest {
			e.handler.OnBestShare(att, false)
		}
		if isShare {
			e.handler.OnShareFound(stratum.ShareSubmission{
				JobID:       job.ID,
				Extranonce2: en2Hex,
				NTimeHex:    ntimeHex,
				NonceHex:    nonceHex,
				HashDisplay: display,
				Diff:        diff,
				IsBlock:     isBlock,
				Height:      job.Height,
			})
		}
	}
}

// MakeOfflineJob builds a synthetic deterministic block template for OFFLINE_MODE testing.
// Clearly separated from mainnet Stratum jobs.
func MakeOfflineJob() stratum.Job {
	return MakeOfflineJobSeq(0)
}

// MakeOfflineJobSeq builds a synthetic block template with advancing height and prevHash
// so offline simulation can exercise per-block summaries.
func MakeOfflineJobSeq(seq uint64) stratum.Job {
	height := int64(900000) + int64(seq)
	prevHex := fmt.Sprintf("00000000000000000002a7c4c1e48d76c5a37902165a270156b7a8d7%08x", uint32(0x2728a054+seq))
	prev, _ := btc.StratumPrevHashToHeader(prevHex)
	// Synthetic coinb1 encoding BIP34 height as 3-byte little-endian push.
	hLE := fmt.Sprintf("%02x%02x%02x", byte(height), byte(height>>8), byte(height>>16))
	coinb1, _ := hex.DecodeString("01000000" + "01" + "0000000000000000000000000000000000000000000000000000000000000000" + "ffffffff" + "10" + "03" + hLE + "00")
	coinb2, _ := hex.DecodeString("ffffffff0100f2052a010000001976a914000000000000000000000000000000000000000088ac00000000")
	parsedHeight, _ := btc.ExtractBIP34Height(coinb1)
	const nbits uint32 = 0x17034219 // Realistic high mainnet difficulty
	return stratum.Job{
		ID:              fmt.Sprintf("sim-%d-%d", seq, time.Now().Unix()),
		PrevHash:        prev,
		PrevHashHex:     prevHex,
		CoinB1:          coinb1,
		CoinB2:          coinb2,
		Extranonce1:     []byte{0xde, 0xad, 0xbe, 0xef},
		Extranonce2Size: 4,
		MerkleBranches:  nil,
		Version:         0x20000000,
		NBits:           nbits,
		NTime:           uint32(time.Now().Unix()),
		CleanJobs:       true,
		NetworkDiff:     btc.NetworkDifficulty(nbits),
		BlockTargetBE:   btc.TargetToBytesBE(btc.NBitsToTarget(nbits)),
		Height:          parsedHeight,
		ReceivedAt:      time.Now(),
	}
}
