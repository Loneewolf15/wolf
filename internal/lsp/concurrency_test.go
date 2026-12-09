package lsp

import (
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"
)

// A custom pipe that can simulate Stdin and Stdout
type mockPipe struct {
	reader *io.PipeReader
	writer *io.PipeWriter
}

func newMockPipe() *mockPipe {
	r, w := io.Pipe()
	return &mockPipe{reader: r, writer: w}
}

func (p *mockPipe) Write(b []byte) (n int, err error) {
	return p.writer.Write(b)
}

func TestLSPConcurrentEvents(t *testing.T) {
	// 1. Create a server with mocked stdout/stdin
	server := NewServer()

	// 2. We don't start the full scanner loop so it doesn't block the test,
	// instead we just call server.handleMessage directly concurrently.

	// Helper to send a simulated DidChange
	sendChange := func(uri, text string) {
		msg := map[string]interface{}{
			"jsonrpc": "2.0",
			"method":  "textDocument/didChange",
			"params": map[string]interface{}{
				"textDocument": map[string]interface{}{
					"uri": uri,
				},
				"contentChanges": []map[string]interface{}{
					{"text": text},
				},
			},
		}
		b, _ := json.Marshal(msg)
		server.handleMessage(b)
	}

	// Helper to send a simulated Hover
	sendHover := func(uri string, line, col int) {
		msg := map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "textDocument/hover",
			"params": map[string]interface{}{
				"textDocument": map[string]interface{}{
					"uri": uri,
				},
				"position": map[string]interface{}{
					"line":      line,
					"character": col,
				},
			},
		}
		b, _ := json.Marshal(msg)
		server.handleMessage(b)
	}

	// Launch concurrent changes and reads
	var wg sync.WaitGroup
	
	// Start 10 rapid changes to trigger checkFile in background
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			sendChange("file:///test.wolf", "func test() {}")
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Start 10 rapid hovers to trigger read locks
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			sendHover("file:///test.wolf", 0, 0)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	wg.Wait()
	
	// Wait a moment for background compilations to finish
	time.Sleep(200 * time.Millisecond)

	// If we got here without a race condition or panic, the synchronization logic is working!
	
	// Validate Document State Isolation
	prog := server.handler.getProgram("file:///test.wolf")
	if prog == nil {
		t.Fatalf("expected program to be parsed")
	}
}
