package main

import (
	"context"
	"flag"
	"fmt"
	"html"
	"log"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"btc-lottery-miner/internal/btc"
	"btc-lottery-miner/internal/config"
	"btc-lottery-miner/internal/miner"
	"btc-lottery-miner/internal/state"
	"btc-lottery-miner/internal/stratum"
	"btc-lottery-miner/internal/telegram"
)

type app struct {
	cfg     config.Config
	store   *state.Store
	engine  *miner.Engine
	stratum *stratum.Client
	bot     *telegram.Bot
	ctx     context.Context

	mu               sync.Mutex
	reportInterval   time.Duration
	intervalCh       chan time.Duration
	lastBestNotifyAt time.Time
	lastPoolNotifyAt time.Time
	lastSavedHashes  uint64
	lastSavedAt      time.Time

	lastJobAt    time.Time // guarded by mu
	payoutScript []byte
	payoutBad    bool // only touched by the stratum read goroutine
}

func main() {
	envPath := flag.String("env", ".env", "path to optional .env config file")
	flag.Parse()

	cfg, err := config.Load(*envPath)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	store, err := state.Open(cfg.StateFile)
	if err != nil {
		log.Fatalf("state load error (%s): %v", cfg.StateFile, err)
	}

	// Values set with /duty and /interval override the config file.
	{
		saved := store.Snapshot()
		if saved.DutyCycle >= 1 && saved.DutyCycle <= 100 {
			cfg.DutyCycle = saved.DutyCycle
		}
		if d := time.Duration(saved.ReportIntervalSec) * time.Second; d >= 10*time.Second && d <= 24*time.Hour {
			cfg.ReportInterval = d
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	a := &app{
		cfg:            cfg,
		store:          store,
		ctx:            ctx,
		reportInterval: cfg.ReportInterval,
		intervalCh:     make(chan time.Duration, 4),
		lastSavedAt:    time.Now(),
	}

	a.engine = miner.NewEngine(cfg.Threads, cfg.DutyCycle, cfg.OfflineMode, a)

	if cfg.TelegramEnabled {
		a.bot = telegram.NewBot(cfg.TelegramBotToken, cfg.TelegramChatID, a.handleCommand)
	}

	if !cfg.OfflineMode {
		a.payoutScript, err = btc.AddressScript(cfg.BTCAddress)
		if err != nil {
			log.Fatalf("BTC_ADDRESS: %v", err)
		}
		a.stratum = stratum.NewClient(
			cfg.StratumAddr(),
			cfg.WorkerUsername(),
			cfg.StratumPass,
			"btc-lottery-miner/1.0",
			stratum.Callbacks{
				OnJob:         a.onJob,
				OnDifficulty:  a.onDifficulty,
				OnShareResult: a.onShareResult,
				OnConnected:   a.onConnected,
				OnDisconnect:  a.onDisconnect,
			},
		)
		a.stratum.SuggestDiff = cfg.SuggestDiff
	}

	log.Printf("========================================")
	log.Printf("  BTC Idle Solo Lottery Miner v1.0")
	log.Printf("========================================")
	if cfg.OfflineMode {
		log.Printf("mode:       OFFLINE SIMULATION (no real pool submissions)")
	} else {
		log.Printf("pool:       %s", cfg.StratumAddr())
		log.Printf("worker:     %s", cfg.WorkerUsername())
	}
	log.Printf("threads:    %d | duty cycle: %d%%", cfg.Threads, cfg.DutyCycle)
	log.Printf("report:     every %s | block summaries: %v | min best alert diff: %g", cfg.ReportInterval, cfg.NotifyBlockSummary, cfg.MinNotifyDiff)
	log.Printf("telegram:   %v", cfg.TelegramEnabled)
	snap := store.Snapshot()
	log.Printf("lifetime:   %s hashes | %d blocks | best diff: %s", fmtCount(snap.TotalHashes), snap.BlocksAttempted, fmtDiff(snap.BestDiff))

	var wg sync.WaitGroup

	// Start Telegram bot loop.
	if a.bot != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.bot.Run(ctx)
		}()
		a.bot.Send(a.formatStartupMessage(snap))
	}

	// Start Stratum client OR synthetic offline job refresher.
	if a.stratum != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.stratum.Run(ctx)
		}()
	} else {
		var simSeq uint64
		a.engine.SetJob(miner.MakeOfflineJobSeq(simSeq))
		a.engine.SetPoolDifficulty(1.0)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					simSeq++
					a.engine.SetJob(miner.MakeOfflineJobSeq(simSeq))
				}
			}
		}()
	}

	if a.stratum != nil {
		a.mu.Lock()
		if a.lastJobAt.IsZero() {
			a.lastJobAt = time.Now()
		}
		a.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.watchdogLoop(ctx)
		}()
	}

	// Start mining engine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.engine.Run(ctx)
	}()

	// Start persistence & periodic Telegram report loops.
	wg.Add(2)
	go func() {
		defer wg.Done()
		a.persistLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		a.reportLoop(ctx)
	}()

	<-ctx.Done()
	log.Printf("[main] shutting down gracefully...")

	a.flushStats()
	if a.bot != nil {
		st := a.engine.Stats()
		a.bot.Send(fmt.Sprintf(
			"🛑 <b>BTC Idle Miner Stopped</b>\nSession hashes: <code>%s</code>\nSession uptime: <code>%s</code>\nBest diff (session): <code>%s</code>",
			fmtCount(st.SessionHashes),
			fmtDuration(st.SessionUptime),
			fmtDiff(st.SessionBest.Diff),
		))
		a.bot.Flush(5 * time.Second)
	}

	wg.Wait()
	log.Printf("[main] goodbye")
}

// --- Miner EventHandler ---

func (a *app) OnBestShare(att state.Attempt, _ bool) {
	allTime := a.store.RecordBest(att)
	if allTime {
		log.Printf("[best] NEW ALL-TIME BEST diff=%s hash=%s height=%d", fmtDiff(att.Diff), att.Hash, att.Height)
	}

	if a.bot == nil || att.Diff < a.cfg.MinNotifyDiff {
		return
	}

	a.mu.Lock()
	elapsed := time.Since(a.lastBestNotifyAt)
	shouldSend := elapsed >= a.cfg.BestNotifyCooldown
	if shouldSend {
		a.lastBestNotifyAt = time.Now()
	}
	a.mu.Unlock()

	if !shouldSend {
		return
	}

	label := "Personal Best Attempt (Session)"
	if allTime {
		label = "NEW ALL-TIME BEST Attempt"
	}
	a.bot.Send(a.formatAttemptMessage(label, att))
}

func (a *app) OnShareFound(sub stratum.ShareSubmission) {
	a.store.RecordSubmit(sub.IsBlock)

	if sub.IsBlock {
		log.Printf("!!! POTENTIAL BITCOIN BLOCK FOUND !!! height=%d diff=%s hash=%s nonce=%s",
			sub.Height, fmtDiff(sub.Diff), sub.HashDisplay, sub.NonceHex)
	} else {
		log.Printf("[share] candidate found diff=%s hash=%s", fmtDiff(sub.Diff), sub.HashDisplay)
	}

	if a.stratum != nil && !a.cfg.OfflineMode {
		if err := a.stratum.Submit(sub); err != nil {
			log.Printf("[share] submit failed: %v", err)
			if a.bot != nil && sub.IsBlock {
				_ = a.bot.SendPriority(a.ctx, fmt.Sprintf(
					"🚨🚨 <b>POTENTIAL BLOCK FOUND (SUBMIT ERROR)</b> 🚨🚨\n"+
						"Height: <code>%d</code>\nHash: <code>%s</code>\nDiff: <code>%s</code>\n"+
						"Job: <code>%s</code> | Nonce: <code>%s</code> | EN2: <code>%s</code>\n"+
						"Error: <code>%s</code>",
					sub.Height, sub.HashDisplay, fmtDiff(sub.Diff),
					html.EscapeString(sub.JobID), sub.NonceHex, sub.Extranonce2,
					html.EscapeString(err.Error()),
				))
			}
		}
	}

	if a.bot != nil && sub.IsBlock {
		msg := fmt.Sprintf(
			"🚨 <b>Block candidate found</b> (awaiting pool confirmation)\n"+
				"Mode: <b>%s</b>\n"+
				"Block Height: <code>%d</code>\n"+
				"Block Hash: <code>%s</code>\n"+
				"Difficulty: <code>%s</code>\n"+
				"Job ID: <code>%s</code>\n"+
				"Nonce: <code>%s</code> | NTime: <code>%s</code> | EN2: <code>%s</code>",
			a.modeLabel(),
			sub.Height,
			sub.HashDisplay,
			fmtDiff(sub.Diff),
			html.EscapeString(sub.JobID),
			sub.NonceHex,
			sub.NTimeHex,
			sub.Extranonce2,
		)
		_ = a.bot.SendPriority(a.ctx, msg)
	}
}

func (a *app) OnBlockComplete(bs state.BlockSummary) {
	a.store.RecordBlockSummary(bs)
	log.Printf("[block] finished %s | hashes=%s (%s avg) | jobs=%d | dur=%s | best=%s | next=%s",
		fmtHeight(bs.Height),
		fmtExactInt(bs.HashesTried),
		fmtHashrate(bs.AvgHPS),
		bs.JobCount,
		fmtDuration(time.Duration(bs.DurationSec*float64(time.Second))),
		fmtDiff(bs.BestDiff),
		fmtHeight(bs.NextHeight),
	)
	if a.bot == nil || !a.cfg.NotifyBlockSummary {
		return
	}
	a.bot.Send(a.formatBlockSummaryMessage(bs))
}

// --- Stratum Callbacks ---

func (a *app) onJob(job stratum.Job) {
	a.mu.Lock()
	a.lastJobAt = time.Now()
	a.mu.Unlock()

	tx := append([]byte{}, job.CoinB1...)
	tx = append(tx, job.Extranonce1...)
	tx = append(tx, make([]byte, job.Extranonce2Size)...)
	tx = append(tx, job.CoinB2...)
	if !btc.PaysMajority(tx, a.payoutScript) {
		a.engine.SetBlocked(true)
		log.Printf("[security] job %q does not pay BTC_ADDRESS; mining stopped", job.ID)
		if a.bot != nil && !a.payoutBad {
			a.bot.Send("🚨 <b>Pool job does not pay your address.</b> Mining stopped until a valid job arrives.")
		}
		a.payoutBad = true
		return
	}
	a.payoutBad = false
	a.engine.SetJob(job)
	a.engine.SetBlocked(false)
	if a.cfg.NotifyNewJobs && a.bot != nil {
		a.bot.Send(fmt.Sprintf(
			"📦 <b>New Block Template</b>\nHeight: <code>%s</code>\nJob: <code>%s</code>\nNetwork Diff: <code>%s</code>",
			fmtHeight(job.Height), html.EscapeString(job.ID), fmtDiff(job.NetworkDiff),
		))
	}
}

func (a *app) onDifficulty(diff float64) {
	log.Printf("[stratum] pool difficulty set to %s", fmtDiff(diff))
	a.engine.SetPoolDifficulty(diff)
}

func (a *app) onShareResult(res stratum.ShareResult) {
	a.store.RecordShareResult(res.Accepted)
	if res.Accepted {
		log.Printf("[share] ACCEPTED diff=%s job=%s", fmtDiff(res.Submission.Diff), res.Submission.JobID)
	} else {
		log.Printf("[share] REJECTED diff=%s reason=%s", fmtDiff(res.Submission.Diff), res.Reason)
	}
	if a.bot == nil {
		return
	}
	if res.Accepted {
		title := "Share Accepted by Pool"
		if res.Submission.IsBlock {
			title = "🎉 BLOCK ACCEPTED by Pool"
		}
		a.bot.Send(fmt.Sprintf(
			"✅ <b>"+title+"</b>\nDiff: <code>%s</code>\nHash: <code>%s</code>\nJob: <code>%s</code>",
			fmtDiff(res.Submission.Diff), res.Submission.HashDisplay, html.EscapeString(res.Submission.JobID),
		))
	} else {
		a.bot.Send(fmt.Sprintf(
			"⚠️ <b>Share Rejected</b>\nDiff: <code>%s</code>\nReason: <code>%s</code>",
			fmtDiff(res.Submission.Diff), html.EscapeString(res.Reason),
		))
	}
}

func (a *app) onConnected(addr, en1 string, en2Size int) {
	if !a.cfg.NotifyPoolEvents || a.bot == nil {
		return
	}
	a.mu.Lock()
	ok := time.Since(a.lastPoolNotifyAt) > 30*time.Second
	if ok {
		a.lastPoolNotifyAt = time.Now()
	}
	a.mu.Unlock()
	if !ok {
		return
	}
	a.bot.Send(fmt.Sprintf(
		"🟢 <b>Connected to Solo Pool</b>\nPool: <code>%s</code>\nWorker: <code>%s</code>\nExtranonce: <code>%s</code> (%d bytes)",
		html.EscapeString(addr), html.EscapeString(a.cfg.WorkerUsername()), en1, en2Size,
	))
}

func (a *app) onDisconnect(addr string, err error) {
	if !a.cfg.NotifyPoolEvents || a.bot == nil {
		return
	}
	a.mu.Lock()
	ok := time.Since(a.lastPoolNotifyAt) > time.Minute
	if ok {
		a.lastPoolNotifyAt = time.Now()
	}
	a.mu.Unlock()
	if !ok {
		return
	}
	a.bot.Send(fmt.Sprintf(
		"🔴 <b>Pool Disconnected</b>\nPool: <code>%s</code>\nError: <code>%s</code>\nRetrying automatically...",
		html.EscapeString(addr), html.EscapeString(err.Error()),
	))
}

// --- Background Loops ---

func (a *app) persistLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.flushStats()
		}
	}
}

func (a *app) flushStats() {
	st := a.engine.Stats()
	now := time.Now()

	a.mu.Lock()
	dHashes := st.SessionHashes - a.lastSavedHashes
	dSec := now.Sub(a.lastSavedAt).Seconds()
	a.lastSavedHashes = st.SessionHashes
	a.lastSavedAt = now
	a.mu.Unlock()

	if dSec < 0 {
		dSec = 0
	}
	a.store.AddHashesAndUptime(dHashes, dSec)
	if err := a.store.Save(); err != nil {
		log.Printf("[state] save error: %v", err)
	}
}

func (a *app) reportLoop(ctx context.Context) {
	if a.bot == nil {
		<-ctx.Done()
		return
	}
	a.mu.Lock()
	interval := a.reportInterval
	a.mu.Unlock()

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case newInterval := <-a.intervalCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			interval = newInterval
			timer.Reset(interval)
		case <-timer.C:
			a.bot.Send(a.formatStatusMessage("⛏ <b>Mining Summary</b>"))
			timer.Reset(interval)
		}
	}
}

// --- Telegram Commands ---

func (a *app) handleCommand(cmd, args string) string {
	switch cmd {
	case "/start", "/help":
		return "<b>BTC Idle Solo Miner Commands</b>\n" +
			"/status — Live hashrate, current block &amp; hashes tried\n" +
			"/blocks — Recent completed blocks &amp; hashes per block\n" +
			"/best — Session &amp; all-time best attempted block\n" +
			"/recent — Top recent attempted block hashes\n" +
			"/odds — Chance of finding a block at the current hashrate\n" +
			"/pause — Pause hashing (keeps bot alive)\n" +
			"/resume — Resume hashing\n" +
			"/duty &lt;1-100&gt; — Set CPU duty cycle %\n" +
			"/interval &lt;dur&gt; — Set digest interval (e.g. 5m, 1h)\n" +
			"/help — Show this message"

	case "/status":
		return a.formatStatusMessage("📊 <b>Miner Status</b>")

	case "/blocks":
		snap := a.store.Snapshot()
		st := a.engine.Stats()
		var b strings.Builder
		b.WriteString("🧱 <b>Block History (Hashes per Block)</b>\n")
		if st.CurrentBlock.PrevHash != "" {
			fmt.Fprintf(&b, "\n<b>Current Block %s (in progress)</b>\n"+
				"Hashes tried: <code>%s</code> (%s)\n"+
				"Elapsed: <code>%s</code> | Jobs: <code>%d</code> | Best diff: <code>%s</code>\n",
				fmtHeight(st.CurrentBlock.Height),
				fmtExactInt(st.CurrentBlock.HashesTried),
				fmtCount(st.CurrentBlock.HashesTried),
				fmtDuration(st.CurrentBlock.Elapsed),
				st.CurrentBlock.JobCount,
				fmtDiff(st.CurrentBlock.BestDiff),
			)
		}
		if len(snap.RecentBlocks) == 0 {
			b.WriteString("\nNo completed blocks recorded yet. A summary is sent each time the network advances to a new block.")
			return b.String()
		}
		limit := len(snap.RecentBlocks)
		if limit > 5 {
			limit = 5
		}
		fmt.Fprintf(&b, "\n<b>Last %d Completed Blocks</b> (lifetime: <code>%d</code>)\n", limit, snap.BlocksAttempted)
		for i := 0; i < limit; i++ {
			bs := snap.RecentBlocks[i]
			win := bs.WinningHash
			if len(win) > 20 {
				win = win[:20] + "..."
			}
			fmt.Fprintf(&b,
				"\n%d. <b>Block %s</b> (%s)\n"+
					"   Hashes tried: <code>%s</code> (%s avg)\n"+
					"   Best diff: <code>%s</code> | Jobs: <code>%d</code>\n"+
					"   Winning hash: <code>%s</code>\n",
				i+1,
				fmtHeight(bs.Height),
				fmtDuration(time.Duration(bs.DurationSec*float64(time.Second))),
				fmtExactInt(bs.HashesTried),
				fmtHashrate(bs.AvgHPS),
				fmtDiff(bs.BestDiff),
				bs.JobCount,
				win,
			)
		}
		return b.String()

	case "/best":
		snap := a.store.Snapshot()
		st := a.engine.Stats()
		var b strings.Builder
		b.WriteString("🏆 <b>Best Attempted Blocks</b>\n\n")
		b.WriteString("<b>All-Time Best</b>\n")
		if snap.BestHash == "" {
			b.WriteString("No record yet.\n")
		} else {
			fmt.Fprintf(&b, "Diff: <code>%s</code>\n", fmtDiff(snap.BestDiff))
			fmt.Fprintf(&b, "Hash: <code>%s</code>\n", snap.BestHash)
			fmt.Fprintf(&b, "Block: <code>%s</code> | Nonce: <code>%s</code>\n", fmtHeight(snap.BestHeight), snap.BestNonceHex)
			if st.NetworkDiff > 0 && snap.BestDiff > 0 {
				fmt.Fprintf(&b, "Target Progress: <code>%.3e%%</code> (1 in %s)\n", (snap.BestDiff/st.NetworkDiff)*100, fmtDiff(st.NetworkDiff/snap.BestDiff))
			}
			fmt.Fprintf(&b, "Found: <code>%s</code>\n", snap.BestFoundAt.UTC().Format("2006-01-02 15:04:05 UTC"))
		}
		b.WriteString("\n<b>Session Best</b>\n")
		if st.SessionBest.Hash == "" {
			b.WriteString("Waiting for first hash...\n")
		} else {
			fmt.Fprintf(&b, "Diff: <code>%s</code>\nHash: <code>%s</code>\n", fmtDiff(st.SessionBest.Diff), st.SessionBest.Hash)
		}
		return b.String()

	case "/recent":
		snap := a.store.Snapshot()
		if len(snap.RecentBest) == 0 {
			return "No notable attempted blocks recorded yet."
		}
		var b strings.Builder
		b.WriteString("🧾 <b>Recent Best Attempted Blocks</b>\n\n")
		limit := len(snap.RecentBest)
		if limit > 5 {
			limit = 5
		}
		for i := 0; i < limit; i++ {
			att := snap.RecentBest[i]
			short := att.Hash
			if len(short) > 24 {
				short = short[:24] + "..."
			}
			fmt.Fprintf(&b, "%d. Diff <code>%s</code> | Blk <code>%s</code>\n   <code>%s</code> (%s)\n",
				i+1, fmtDiff(att.Diff), fmtHeight(att.Height), short, att.FoundAt.UTC().Format("01-02 15:04 UTC"))
		}
		return b.String()

	case "/odds":
		st := a.engine.Stats()
		return formatOdds(st.HashrateHPS, st.NetworkDiff)

	case "/pause":
		a.engine.SetPaused(true)
		return "⏸ Mining <b>paused</b>. Send /resume to continue."

	case "/resume":
		a.engine.SetPaused(false)
		return "▶️ Mining <b>resumed</b>."

	case "/duty":
		if args == "" {
			return fmt.Sprintf("Current CPU duty cycle: <code>%d%%</code>. Usage: <code>/duty 25</code>", a.engine.DutyCycle())
		}
		v, err := strconv.Atoi(args)
		if err != nil || v < 1 || v > 100 {
			return "Invalid value. Use an integer between 1 and 100, e.g. <code>/duty 25</code>."
		}
		got := a.engine.SetDutyCycle(v)
		a.store.SetDutyCycle(got)
		a.flushStats()
		return fmt.Sprintf("⚙️ CPU duty cycle updated to <code>%d%%</code>.", got)

	case "/interval":
		a.mu.Lock()
		cur := a.reportInterval
		a.mu.Unlock()
		if args == "" {
			return fmt.Sprintf("Current report interval: <code>%s</code>. Usage: <code>/interval 30m</code>", cur)
		}
		d, err := time.ParseDuration(args)
		if err != nil || d < 10*time.Second || d > 24*time.Hour {
			return "Invalid duration (min 10s, max 24h). Examples: <code>5m</code>, <code>1h</code>."
		}
		a.mu.Lock()
		a.reportInterval = d
		a.mu.Unlock()
		a.store.SetReportInterval(d)
		a.flushStats()
		select {
		case a.intervalCh <- d:
		default:
		}
		return fmt.Sprintf("⏱ Periodic report interval updated to <code>%s</code>.", d)

	default:
		return "Unknown command. Send /help for available commands."
	}
}

// --- Formatting Helpers ---

func (a *app) modeLabel() string {
	if a.cfg.OfflineMode {
		return "OFFLINE SIMULATION"
	}
	return "SOLO MAINNET"
}

func (a *app) formatStartupMessage(snap state.Snapshot) string {
	poolInfo := "<code>" + html.EscapeString(a.cfg.StratumAddr()) + "</code>"
	if a.cfg.OfflineMode {
		poolInfo = "<b>OFFLINE SIMULATION</b> (no mainnet pool)"
	}
	a.mu.Lock()
	ri := a.reportInterval
	a.mu.Unlock()
	return fmt.Sprintf(
		"🚀 <b>BTC Idle Solo Miner Started</b>\n"+
			"Pool: %s\n"+
			"Worker: <code>%s</code>\n"+
			"Threads: <code>%d</code> | Duty: <code>%d%%</code>\n"+
			"Block Summaries: <code>%v</code> | Digest: <code>%s</code>\n"+
			"Lifetime Hashes: <code>%s</code> across <code>%d</code> blocks\n"+
			"All-Time Best Diff: <code>%s</code>\n\n"+
			"Send /help for commands.",
		poolInfo,
		html.EscapeString(a.cfg.WorkerUsername()),
		a.cfg.Threads, a.cfg.DutyCycle,
		a.cfg.NotifyBlockSummary, ri,
		fmtCount(snap.TotalHashes), snap.BlocksAttempted,
		fmtDiff(snap.BestDiff),
	)
}

func (a *app) formatBlockSummaryMessage(bs state.BlockSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🧱 <b>Block %s Completed</b> (%s)\n", fmtHeight(bs.Height), a.modeLabel())
	fmt.Fprintf(&b, "Hashes tried on block: <code>%s</code> (%s)\n", fmtExactInt(bs.HashesTried), fmtCount(bs.HashesTried))
	fmt.Fprintf(&b, "Time mined: <code>%s</code> | Avg: <code>%s</code>\n",
		fmtDuration(time.Duration(bs.DurationSec*float64(time.Second))), fmtHashrate(bs.AvgHPS))
	fmt.Fprintf(&b, "Pool job updates: <code>%d</code> | Shares: <code>%d</code>\n", bs.JobCount, bs.SharesFound)
	fmt.Fprintf(&b, "Network diff: <code>%s</code> | nBits: <code>%s</code>\n", fmtDiff(bs.NetworkDiff), bs.NBitsHex)

	if bs.BestHash != "" {
		fmt.Fprintf(&b, "\n<b>Best Attempt on Block %s</b>\n", fmtHeight(bs.Height))
		fmt.Fprintf(&b, "Diff: <code>%s</code>", fmtDiff(bs.BestDiff))
		if bs.NetworkDiff > 0 && bs.BestDiff > 0 {
			fmt.Fprintf(&b, " (1 in %s)", fmtDiff(bs.NetworkDiff/bs.BestDiff))
		}
		fmt.Fprintf(&b, "\nNonce: <code>%s</code>\n<code>%s</code>\n", bs.BestNonceHex, bs.BestHash)
	}

	if bs.WinningHash != "" {
		fmt.Fprintf(&b, "\n<b>Winning Block Hash (%s)</b>\n<code>%s</code>", fmtHeight(bs.Height), bs.WinningHash)
		if !a.cfg.OfflineMode {
			fmt.Fprintf(&b, "\n<a href=\"https://mempool.space/block/%s\">View on mempool.space</a>", bs.WinningHash)
		}
	}

	fmt.Fprintf(&b, "\n\n➡️ Now mining block <code>%s</code>", fmtHeight(bs.NextHeight))
	return b.String()
}

func (a *app) formatAttemptMessage(title string, att state.Attempt) string {
	var closeness string
	if att.NetworkDiff > 0 && att.Diff > 0 {
		closeness = fmt.Sprintf("\nOdds vs Network: <code>1 in %s</code>", fmtDiff(att.NetworkDiff/att.Diff))
	}
	return fmt.Sprintf(
		"✨ <b>%s</b>\n"+
			"Mode: <code>%s</code>\n"+
			"Block: <code>%s</code>\n"+
			"Difficulty: <code>%s</code>%s\n"+
			"Nonce: <code>%s</code>\n"+
			"Hash: <code>%s</code>",
		title, a.modeLabel(), fmtHeight(att.Height), fmtDiff(att.Diff), closeness, att.NonceHex, att.Hash,
	)
}

func (a *app) formatStatusMessage(title string) string {
	st := a.engine.Stats()
	snap := a.store.Snapshot()

	stateLabel := "Mining"
	if st.Paused {
		stateLabel = "Paused"
	} else if !st.HasActiveJob {
		stateLabel = "Waiting for job"
	}

	connLabel := "Simulation"
	if a.stratum != nil {
		if a.stratum.Connected() {
			connLabel = "Connected (" + html.EscapeString(a.cfg.StratumAddr()) + ")"
		} else {
			connLabel = "Reconnecting..."
		}
	}

	var curBlockSection string
	if st.CurrentBlock.PrevHash != "" {
		shortPrev := st.CurrentBlock.PrevHash
		if len(shortPrev) > 20 {
			shortPrev = shortPrev[:20] + "..."
		}
		curBlockSection = fmt.Sprintf(
			"\n\n<b>Current Block %s</b>\n"+
				"Hashes tried: <code>%s</code> (%s)\n"+
				"Elapsed: <code>%s</code> | Jobs: <code>%d</code> | nBits: <code>%s</code>\n"+
				"Best on block: <code>%s</code>\n"+
				"Prev block: <code>%s</code>",
			fmtHeight(st.CurrentBlock.Height),
			fmtExactInt(st.CurrentBlock.HashesTried), fmtCount(st.CurrentBlock.HashesTried),
			fmtDuration(st.CurrentBlock.Elapsed), st.CurrentBlock.JobCount, st.CurrentBlock.NBitsHex,
			fmtDiff(st.CurrentBlock.BestDiff),
			shortPrev,
		)
	}

	var latestLine string
	if st.LastAttempt.Hash != "" {
		latestLine = fmt.Sprintf(
			"\n\n<b>Latest Attempted Block Hash</b>\n<code>%s</code>\nDiff: <code>%s</code> | Nonce: <code>%s</code>",
			st.LastAttempt.Hash, fmtDiff(st.LastAttempt.Diff), st.LastAttempt.NonceHex,
		)
	}

	a.mu.Lock()
	savedHashes := a.lastSavedHashes
	a.mu.Unlock()
	totalHashes := snap.TotalHashes
	if st.SessionHashes > savedHashes {
		totalHashes += st.SessionHashes - savedHashes
	}
	totalUptime := time.Duration(snap.TotalUptimeSec) * time.Second

	return fmt.Sprintf(
		"%s\n"+
			"State: <b>%s</b> (%s)\n"+
			"Pool: %s\n"+
			"Block: <code>%s</code> | Net Diff: <code>%s</code>\n"+
			"Hashrate: <code>%s</code> (%dT @ %d%%)\n"+
			"Session: <code>%s</code> hashes | <code>%s</code>\n"+
			"Lifetime: <code>%s</code> hashes | <code>%d</code> blocks | <code>%s</code>\n"+
			"Best Diff: <code>%s</code> (session) / <code>%s</code> (all-time)\n"+
			"Shares: <code>%d</code> acc / <code>%d</code> rej | Blocks found: <code>%d</code>%s%s",
		title,
		stateLabel, a.modeLabel(),
		connLabel,
		fmtHeight(st.CurrentHeight), fmtDiff(st.NetworkDiff),
		fmtHashrate(st.HashrateHPS), st.Threads, st.DutyCycle,
		fmtCount(st.SessionHashes), fmtDuration(st.SessionUptime),
		fmtCount(totalHashes), snap.BlocksAttempted, fmtDuration(totalUptime),
		fmtDiff(st.SessionBest.Diff), fmtDiff(snap.BestDiff),
		snap.SharesAccepted, snap.SharesRejected, snap.BlocksFound,
		curBlockSection,
		latestLine,
	)
}

func fmtExactInt(n uint64) string {
	s := strconv.FormatUint(n, 10)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		b.WriteByte(',')
	}
	for i := rem; i < len(s); i += 3 {
		b.WriteString(s[i : i+3])
		if i+3 < len(s) {
			b.WriteByte(',')
		}
	}
	return b.String()
}

func fmtHashrate(hps float64) string {
	switch {
	case hps >= 1e9:
		return fmt.Sprintf("%.2f GH/s", hps/1e9)
	case hps >= 1e6:
		return fmt.Sprintf("%.2f MH/s", hps/1e6)
	case hps >= 1e3:
		return fmt.Sprintf("%.2f kH/s", hps/1e3)
	default:
		return fmt.Sprintf("%.0f H/s", hps)
	}
}

func fmtCount(n uint64) string {
	f := float64(n)
	switch {
	case f >= 1e15:
		return fmt.Sprintf("%.2fP", f/1e15)
	case f >= 1e12:
		return fmt.Sprintf("%.2fT", f/1e12)
	case f >= 1e9:
		return fmt.Sprintf("%.2fB", f/1e9)
	case f >= 1e6:
		return fmt.Sprintf("%.2fM", f/1e6)
	case f >= 1e3:
		return fmt.Sprintf("%.2fK", f/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func fmtDiff(d float64) string {
	if d == 0 || math.IsNaN(d) {
		return "0"
	}
	if math.IsInf(d, 0) {
		return "inf"
	}
	switch {
	case d >= 1e12:
		return fmt.Sprintf("%.2fT", d/1e12)
	case d >= 1e9:
		return fmt.Sprintf("%.2fG", d/1e9)
	case d >= 1e6:
		return fmt.Sprintf("%.2fM", d/1e6)
	case d >= 1e3:
		return fmt.Sprintf("%.2fK", d/1e3)
	case d >= 1:
		return fmt.Sprintf("%.4f", d)
	default:
		return fmt.Sprintf("%.6f", d)
	}
}

func fmtHeight(h int64) string {
	if h <= 0 {
		return "unknown"
	}
	return fmt.Sprintf("#%d", h)
}

func fmtDuration(d time.Duration) string {
	d = d.Round(time.Second)
	days := d / (24 * time.Hour)
	d %= 24 * time.Hour
	hours := d / time.Hour
	d %= time.Hour
	mins := d / time.Minute
	d %= time.Minute
	secs := d / time.Second
	if days > 0 {
		return fmt.Sprintf("%dd %dh %dm", days, hours, mins)
	}
	if hours > 0 {
		return fmt.Sprintf("%dh %dm %ds", hours, mins, secs)
	}
	if mins > 0 {
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	return fmt.Sprintf("%ds", secs)
}
