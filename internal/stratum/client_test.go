package stratum

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestStratumClientRoundTrip(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Mock Stratum v1 server.
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		sc := bufio.NewScanner(conn)
		write := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = conn.Write(append(b, '\n'))
		}

		for sc.Scan() {
			var req struct {
				ID     uint64 `json:"id"`
				Method string `json:"method"`
			}
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				return
			}
			switch req.Method {
			case "mining.subscribe":
				write(map[string]any{
					"id":     req.ID,
					"result": []any{[]any{[]string{"mining.notify", "sub1"}}, "deadbeef", 4},
					"error":  nil,
				})
			case "mining.authorize":
				write(map[string]any{"id": req.ID, "result": true, "error": nil})
				write(map[string]any{"id": nil, "method": "mining.set_difficulty", "params": []any{2.5}})
				write(map[string]any{
					"id":     nil,
					"method": "mining.notify",
					"params": []any{
						"job123",
						"0000000000000000000000000000000000000000000000000000000000000000",
						"01000000010000000000000000000000000000000000000000000000000000000000000000ffffffff1003a0bb0d00",
						"ffffffff0100f2052a01000000",
						[]string{},
						"20000000",
						"1d00ffff",
						"65000000",
						true,
					},
				})
			case "mining.submit":
				write(map[string]any{"id": req.ID, "result": true, "error": nil})
			}
		}
	}()

	jobCh := make(chan Job, 1)
	diffCh := make(chan float64, 1)
	resCh := make(chan ShareResult, 1)
	connCh := make(chan struct{}, 1)

	client := NewClient(ln.Addr().String(), "bc1qtest.w1", "x", "test/1", Callbacks{
		OnConnected:   func(string, string, int) { connCh <- struct{}{} },
		OnDifficulty:  func(d float64) { diffCh <- d },
		OnJob:         func(j Job) { jobCh <- j },
		OnShareResult: func(r ShareResult) { resCh <- r },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go client.Run(ctx)

	select {
	case <-connCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for Stratum connection")
	}

	select {
	case d := <-diffCh:
		if d != 2.5 {
			t.Fatalf("expected difficulty 2.5, got %f", d)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for set_difficulty")
	}

	var job Job
	select {
	case job = <-jobCh:
		if job.ID != "job123" || job.Height != 900000 || job.Extranonce2Size != 4 {
			t.Fatalf("unexpected job fields: %+v", job)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for mining.notify")
	}

	err = client.Submit(ShareSubmission{
		JobID:       job.ID,
		Extranonce2: "01000000",
		NTimeHex:    "65000000",
		NonceHex:    "00000001",
		Diff:        2.5,
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}

	select {
	case res := <-resCh:
		if !res.Accepted {
			t.Fatalf("expected share accepted, got %+v", res)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for submit result")
	}
}
