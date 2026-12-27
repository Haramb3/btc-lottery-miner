package miner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"btc-lottery-miner/internal/btc"
	"btc-lottery-miner/internal/state"
	"btc-lottery-miner/internal/stratum"
)

type captureHandler struct {
	mu      sync.Mutex
	bests   []state.Attempt
	shares  []stratum.ShareSubmission
	blocks  []state.BlockSummary
	shareCh chan stratum.ShareSubmission
	blockCh chan state.BlockSummary
}

func newCaptureHandler() *captureHandler {
	return &captureHandler{
		shareCh: make(chan stratum.ShareSubmission, 4),
		blockCh: make(chan state.BlockSummary, 4),
	}
}

func (c *captureHandler) OnBestShare(att state.Attempt, _ bool) {
	c.mu.Lock()
	c.bests = append(c.bests, att)
	c.mu.Unlock()
}

func (c *captureHandler) OnShareFound(sub stratum.ShareSubmission) {
	c.mu.Lock()
	c.shares = append(c.shares, sub)
	c.mu.Unlock()
	select {
	case c.shareCh <- sub:
	default:
	}
}

func (c *captureHandler) OnBlockComplete(bs state.BlockSummary) {
	c.mu.Lock()
	c.blocks = append(c.blocks, bs)
	c.mu.Unlock()
	select {
	case c.blockCh <- bs:
	default:
	}
}

func TestMakeOfflineJobHeight(t *testing.T) {
	job := MakeOfflineJob()
	if job.Height != 900000 {
		t.Fatalf("expected synthetic BIP34 height 900000, got %d", job.Height)
	}
	if job.NetworkDiff <= 0 {
		t.Fatalf("expected positive network diff, got %f", job.NetworkDiff)
	}
}

func TestEngineTracksHashesPerBlock(t *testing.T) {
	h := newCaptureHandler()
	eng := NewEngine(1, 100, true, h)

	job1a := MakeOfflineJobSeq(0)
	job1b := MakeOfflineJobSeq(0) // Same prevHash, refreshed template
	job1b.ID = "sim-0-refresh"
	job2 := MakeOfflineJobSeq(1) // New prevHash -> block 900001

	eng.SetJob(job1a)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() {
		eng.Run(ctx)
		close(done)
	}()

	// Let worker run on block 900000, then send a template refresh (must NOT finish block).
	time.Sleep(40 * time.Millisecond)
	eng.SetJob(job1b)
	time.Sleep(40 * time.Millisecond)

	select {
	case unexpected := <-h.blockCh:
		t.Fatalf("template refresh on same prevHash must not finalize block, got: %+v", unexpected)
	default:
	}

	// Advance to block 900001 -> must emit summary for block 900000.
	eng.SetJob(job2)

	select {
	case bs := <-h.blockCh:
		if bs.Height != 900000 || bs.NextHeight != 900001 {
			t.Fatalf("unexpected heights: got %d -> %d", bs.Height, bs.NextHeight)
		}
		if bs.JobCount != 2 {
			t.Fatalf("expected 2 job updates on block 900000, got %d", bs.JobCount)
		}
		if bs.HashesTried == 0 {
			t.Fatal("expected >0 hashes tried on block 900000")
		}
		if bs.BestDiff <= 0 || bs.BestHash == "" {
			t.Fatalf("expected recorded best attempt on block 900000, got diff=%f hash=%q", bs.BestDiff, bs.BestHash)
		}
		wantWin := btc.DisplayHash(job2.PrevHash)
		if bs.WinningHash != wantWin {
			t.Fatalf("winning hash mismatch:\n got: %s\nwant: %s", bs.WinningHash, wantWin)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for OnBlockComplete summary")
	}

	cancel()
	<-done
}

func TestEngineFindsEasyBlock(t *testing.T) {
	h := newCaptureHandler()
	eng := NewEngine(1, 100, true, h)

	// Make a very easy block target (diff ~ 0.0001 -> takes only a handful of hashes).
	easyTarget := btc.DiffToTarget(0.0001)
	job := MakeOfflineJob()
	job.BlockTargetBE = btc.TargetToBytesBE(easyTarget)
	eng.SetJob(job)
	eng.SetPoolDifficulty(0.0001)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() {
		eng.Run(ctx)
		close(done)
	}()

	select {
	case sub := <-h.shareCh:
		if !sub.IsBlock {
			t.Fatalf("expected block candidate, got non-block share: %+v", sub)
		}
		if sub.HashDisplay == "" || len(sub.HashDisplay) != 64 {
			t.Fatalf("invalid display hash: %q", sub.HashDisplay)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for miner to find easy block")
	}

	cancel()
	<-done

	st := eng.Stats()
	if st.SessionHashes == 0 {
		t.Fatal("expected non-zero session hashes")
	}
	if st.SessionBest.Diff <= 0 {
		t.Fatal("expected positive session best difficulty")
	}
}

func TestEnginePauseResumeAndDuty(t *testing.T) {
	eng := NewEngine(1, 25, true, nil)
	if eng.SetDutyCycle(500) != 100 {
		t.Fatal("duty cycle should clamp to 100")
	}
	if eng.SetDutyCycle(0) != 1 {
		t.Fatal("duty cycle should clamp to 1")
	}
	eng.SetPaused(true)
	if !eng.IsPaused() {
		t.Fatal("expected paused state")
	}
	if st := eng.Stats(); st.HashrateHPS != 0 {
		t.Fatalf("expected 0 H/s while paused, got %f", st.HashrateHPS)
	}
	eng.SetPaused(false)
	if eng.IsPaused() {
		t.Fatal("expected resumed state")
	}
}

func BenchmarkSHA256dHeader(b *testing.B) {
	var hdr [80]byte
	var first, last [32]byte
	for i := 0; i < b.N; i++ {
		binary.LittleEndian.PutUint32(hdr[76:80], uint32(i))
		first = sha256.Sum256(hdr[:])
		last = sha256.Sum256(first[:])
	}
	_ = last
}
