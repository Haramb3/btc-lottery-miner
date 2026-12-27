package stratum

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"btc-lottery-miner/internal/btc"
)

// Job represents a mining work unit parsed from a Stratum mining.notify message.
type Job struct {
	ID              string
	PrevHash        [32]byte
	PrevHashHex     string
	CoinB1          []byte
	CoinB2          []byte
	Extranonce1     []byte
	Extranonce2Size int
	MerkleBranches  [][32]byte
	Version         uint32
	NBits           uint32
	NTime           uint32
	CleanJobs       bool
	NetworkDiff     float64
	BlockTargetBE   [32]byte
	Height          int64
	ReceivedAt      time.Time
}

// ShareSubmission represents a candidate share or block submitted to the pool.
type ShareSubmission struct {
	JobID       string
	Extranonce2 string
	NTimeHex    string
	NonceHex    string
	HashDisplay string
	Diff        float64
	IsBlock     bool
	Height      int64
}

// ShareResult reports the pool's response to a mining.submit call.
type ShareResult struct {
	Submission ShareSubmission
	Accepted   bool
	Reason     string
}

// Callbacks receives asynchronous events from the Stratum client.
type Callbacks struct {
	OnJob         func(Job)
	OnDifficulty  func(float64)
	OnShareResult func(ShareResult)
	OnConnected   func(addr string, extranonce1 string, extranonce2Size int)
	OnDisconnect  func(addr string, err error)
}

type pendingSubmit struct {
	sub ShareSubmission
}

// Client manages a persistent Stratum v1 connection with automatic reconnects.
type Client struct {
	addr     string
	username string
	password string
	agent    string

	// SuggestDiff, if above zero, is sent as mining.suggest_difficulty.
	SuggestDiff float64
	cb       Callbacks

	nextID atomic.Uint64

	writeMu sync.Mutex
	conn    net.Conn

	stateMu         sync.RWMutex
	connected       bool
	extranonce1     []byte
	extranonce1Hex  string
	extranonce2Size int
	poolDiff        float64
	lastJobAt       time.Time

	pendingMu      sync.Mutex
	pendingSubmits map[uint64]pendingSubmit
	pendingAuth    map[uint64]chan rpcResponse
}

type rpcRequest struct {
	ID     uint64 `json:"id"`
	Method string `json:"method"`
	Params []any  `json:"params"`
}

type rpcResponse struct {
	ID     *uint64         `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// NewClient constructs a new Stratum v1 client.
func NewClient(addr, username, password, agent string, cb Callbacks) *Client {
	if agent == "" {
		agent = "btc-lottery-miner/1.0"
	}
	return &Client{
		addr:           addr,
		username:       username,
		password:       password,
		agent:          agent,
		cb:             cb,
		poolDiff:       1.0,
		pendingSubmits: make(map[uint64]pendingSubmit),
		pendingAuth:    make(map[uint64]chan rpcResponse),
	}
}

// Run maintains the Stratum connection forever until ctx is cancelled.
func (c *Client) Run(ctx context.Context) {
	backoff := 2 * time.Second
	const maxBackoff = 60 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		start := time.Now()
		err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("[stratum] disconnected from %s: %v", c.addr, err)
			if c.cb.OnDisconnect != nil {
				c.cb.OnDisconnect(c.addr, err)
			}
		}

		// Reset backoff if we stayed connected for at least a minute.
		if time.Since(start) > time.Minute {
			backoff = 2 * time.Second
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// Connected reports whether the client currently has an authorized Stratum session.
func (c *Client) Connected() bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.connected
}

// PoolDifficulty returns the last difficulty sent by the pool.
func (c *Client) PoolDifficulty() float64 {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.poolDiff
}

// Submit sends a mining.submit RPC to the pool.
func (c *Client) Submit(sub ShareSubmission) error {
	id := c.nextID.Add(1)
	c.pendingMu.Lock()
	c.pendingSubmits[id] = pendingSubmit{sub: sub}
	c.pendingMu.Unlock()

	req := rpcRequest{
		ID:     id,
		Method: "mining.submit",
		Params: []any{c.username, sub.JobID, sub.Extranonce2, sub.NTimeHex, sub.NonceHex},
	}
	if err := c.writeJSON(req); err != nil {
		c.pendingMu.Lock()
		delete(c.pendingSubmits, id)
		c.pendingMu.Unlock()
		return err
	}
	return nil
}

func (c *Client) runOnce(ctx context.Context) error {
	dialer := net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}

	c.writeMu.Lock()
	c.conn = conn
	c.writeMu.Unlock()

	defer func() {
		c.stateMu.Lock()
		c.connected = false
		c.stateMu.Unlock()

		c.writeMu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.writeMu.Unlock()
		_ = conn.Close()

		c.pendingMu.Lock()
		for id, ch := range c.pendingAuth {
			close(ch)
			delete(c.pendingAuth, id)
		}
		c.pendingSubmits = make(map[uint64]pendingSubmit)
		c.pendingMu.Unlock()
	}()

	// Close the socket when ctx is cancelled to unblock Scanner.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	readerDone := make(chan error, 1)
	go func() {
		readerDone <- c.readLoop(conn)
	}()

	// Step 1: mining.subscribe
	subResp, err := c.call(ctx, "mining.subscribe", []any{c.agent})
	if err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	if err := c.parseSubscribeResult(subResp); err != nil {
		return fmt.Errorf("parse subscribe: %w", err)
	}

	// Step 2: mining.authorize
	authResp, err := c.call(ctx, "mining.authorize", []any{c.username, c.password})
	if err != nil {
		return fmt.Errorf("authorize: %w", err)
	}
	var authOK bool
	if err := json.Unmarshal(authResp.Result, &authOK); err != nil || !authOK {
		return fmt.Errorf("authorization rejected (result=%s, err=%s)", string(authResp.Result), string(authResp.Error))
	}

	if c.SuggestDiff > 0 {
		// Optional in Stratum: the pool may ignore it, so no reply is awaited.
		if err := c.writeJSON(rpcRequest{ID: c.nextID.Add(1), Method: "mining.suggest_difficulty", Params: []any{c.SuggestDiff}}); err != nil {
			return fmt.Errorf("suggest difficulty: %w", err)
		}
	}

	c.stateMu.Lock()
	c.connected = true
	en1Hex := c.extranonce1Hex
	en2Size := c.extranonce2Size
	c.stateMu.Unlock()

	log.Printf("[stratum] connected & authorized at %s as %s (en1=%s, en2_size=%d)", c.addr, c.username, en1Hex, en2Size)
	if c.cb.OnConnected != nil {
		c.cb.OnConnected(c.addr, en1Hex, en2Size)
	}

	return <-readerDone
}

func (c *Client) call(ctx context.Context, method string, params []any) (rpcResponse, error) {
	id := c.nextID.Add(1)
	ch := make(chan rpcResponse, 1)

	c.pendingMu.Lock()
	c.pendingAuth[id] = ch
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pendingAuth, id)
		c.pendingMu.Unlock()
	}()

	if err := c.writeJSON(rpcRequest{ID: id, Method: method, Params: params}); err != nil {
		return rpcResponse{}, err
	}

	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	select {
	case resp, ok := <-ch:
		if !ok {
			return rpcResponse{}, errors.New("connection closed")
		}
		if len(resp.Error) > 0 && string(resp.Error) != "null" {
			return resp, fmt.Errorf("rpc error: %s", string(resp.Error))
		}
		return resp, nil
	case <-callCtx.Done():
		return rpcResponse{}, callCtx.Err()
	}
}

func (c *Client) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil {
		return errors.New("not connected")
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err = c.conn.Write(data)
	return err
}

func (c *Client) readLoop(conn net.Conn) error {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Minute))
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var msg rpcResponse
		if err := json.Unmarshal(line, &msg); err != nil {
			log.Printf("[stratum] ignoring malformed message: %v", err)
			continue
		}

		if msg.Method != "" {
			c.handleNotification(msg.Method, msg.Params)
			continue
		}

		if msg.ID != nil {
			c.handleResponse(*msg.ID, msg)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return errors.New("EOF from pool")
}

func (c *Client) handleResponse(id uint64, msg rpcResponse) {
	c.pendingMu.Lock()
	if ch, ok := c.pendingAuth[id]; ok {
		delete(c.pendingAuth, id)
		c.pendingMu.Unlock()
		ch <- msg
		return
	}
	if ps, ok := c.pendingSubmits[id]; ok {
		delete(c.pendingSubmits, id)
		c.pendingMu.Unlock()

		var accepted bool
		if err := json.Unmarshal(msg.Result, &accepted); err != nil {
			accepted = false
		}
		reason := ""
		if len(msg.Error) > 0 && string(msg.Error) != "null" {
			reason = string(msg.Error)
		}
		if c.cb.OnShareResult != nil {
			c.cb.OnShareResult(ShareResult{
				Submission: ps.sub,
				Accepted:   accepted,
				Reason:     reason,
			})
		}
		return
	}
	c.pendingMu.Unlock()
}

func (c *Client) parseSubscribeResult(resp rpcResponse) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(resp.Result, &parts); err != nil {
		return err
	}
	if len(parts) < 3 {
		return fmt.Errorf("unexpected subscribe result: %s", string(resp.Result))
	}
	var en1Hex string
	if err := json.Unmarshal(parts[1], &en1Hex); err != nil {
		return fmt.Errorf("extranonce1: %w", err)
	}
	var en2Size int
	if err := json.Unmarshal(parts[2], &en2Size); err != nil {
		return fmt.Errorf("extranonce2_size: %w", err)
	}
	en1, err := hex.DecodeString(en1Hex)
	if err != nil {
		return fmt.Errorf("decode extranonce1: %w", err)
	}
	if en2Size < 1 || en2Size > 16 {
		return fmt.Errorf("invalid extranonce2_size %d", en2Size)
	}

	c.stateMu.Lock()
	c.extranonce1 = en1
	c.extranonce1Hex = en1Hex
	c.extranonce2Size = en2Size
	c.stateMu.Unlock()
	return nil
}

func (c *Client) handleNotification(method string, rawParams json.RawMessage) {
	switch method {
	case "mining.set_difficulty":
		var params []float64
		if err := json.Unmarshal(rawParams, &params); err != nil || len(params) < 1 {
			return
		}
		diff := params[0]
		if diff <= 0 {
			return
		}
		c.stateMu.Lock()
		c.poolDiff = diff
		c.stateMu.Unlock()
		if c.cb.OnDifficulty != nil {
			c.cb.OnDifficulty(diff)
		}

	case "mining.notify":
		job, err := c.parseNotify(rawParams)
		if err != nil {
			log.Printf("[stratum] bad mining.notify: %v", err)
			return
		}
		c.stateMu.Lock()
		c.lastJobAt = time.Now()
		c.stateMu.Unlock()
		if c.cb.OnJob != nil {
			c.cb.OnJob(job)
		}

	case "client.reconnect":
		log.Printf("[stratum] pool requested reconnect")
		c.writeMu.Lock()
		if c.conn != nil {
			_ = c.conn.Close()
		}
		c.writeMu.Unlock()
	}
}

func (c *Client) parseNotify(rawParams json.RawMessage) (Job, error) {
	var params []json.RawMessage
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return Job{}, err
	}
	if len(params) < 9 {
		return Job{}, fmt.Errorf("expected >=9 params, got %d", len(params))
	}

	var jobID, prevHashHex, coinb1Hex, coinb2Hex, versionHex, nbitsHex, ntimeHex string
	var branchHexes []string
	var cleanJobs bool

	if err := json.Unmarshal(params[0], &jobID); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[1], &prevHashHex); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[2], &coinb1Hex); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[3], &coinb2Hex); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[4], &branchHexes); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[5], &versionHex); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[6], &nbitsHex); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[7], &ntimeHex); err != nil {
		return Job{}, err
	}
	if err := json.Unmarshal(params[8], &cleanJobs); err != nil {
		return Job{}, err
	}

	prevHash, err := btc.StratumPrevHashToHeader(prevHashHex)
	if err != nil {
		return Job{}, err
	}
	coinb1, err := hex.DecodeString(coinb1Hex)
	if err != nil {
		return Job{}, err
	}
	coinb2, err := hex.DecodeString(coinb2Hex)
	if err != nil {
		return Job{}, err
	}
	branches, err := btc.DecodeBranches(branchHexes)
	if err != nil {
		return Job{}, err
	}
	version, err := btc.ParseUint32Hex(versionHex)
	if err != nil {
		return Job{}, err
	}
	nbits, err := btc.ParseUint32Hex(nbitsHex)
	if err != nil {
		return Job{}, err
	}
	ntime, err := btc.ParseUint32Hex(ntimeHex)
	if err != nil {
		return Job{}, err
	}

	c.stateMu.RLock()
	en1 := make([]byte, len(c.extranonce1))
	copy(en1, c.extranonce1)
	en2Size := c.extranonce2Size
	c.stateMu.RUnlock()

	height, _ := btc.ExtractBIP34Height(coinb1)
	blockTarget := btc.NBitsToTarget(nbits)

	return Job{
		ID:              jobID,
		PrevHash:        prevHash,
		PrevHashHex:     prevHashHex,
		CoinB1:          coinb1,
		CoinB2:          coinb2,
		Extranonce1:     en1,
		Extranonce2Size: en2Size,
		MerkleBranches:  branches,
		Version:         version,
		NBits:           nbits,
		NTime:           ntime,
		CleanJobs:       cleanJobs,
		NetworkDiff:     btc.NetworkDifficulty(nbits),
		BlockTargetBE:   btc.TargetToBytesBE(blockTarget),
		Height:          height,
		ReceivedAt:      time.Now(),
	}, nil
}
