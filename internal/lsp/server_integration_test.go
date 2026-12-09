package lsp

import (
	"encoding/json"
	"io/ioutil"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLSPInitializeHandshake(t *testing.T) {
	s := NewServer()

	// Intercept stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	s.stdout = w

	// Build an initialize request
	req := RequestMessage{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
	}
	// We use json.RawMessage internally, but sending as a struct stringifies it well
	msgBytes, _ := json.Marshal(req)

	go func() {
		s.handleMessage(msgBytes)
		w.Close()
	}()

	// Read response
	out, err := ioutil.ReadAll(r)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}

	responseStr := string(out)
	if !strings.Contains(responseStr, "Content-Length:") {
		t.Fatalf("response missing Content-Length header: %s", responseStr)
	}
	if !strings.Contains(responseStr, `"jsonrpc":"2.0"`) {
		t.Fatalf("response missing jsonrpc version: %s", responseStr)
	}
	if !strings.Contains(responseStr, `"id":1`) {
		t.Fatalf("response missing request ID: %s", responseStr)
	}
	if !strings.Contains(responseStr, `textDocumentSync`) {
		t.Fatalf("response missing capabilities: %s", responseStr)
	}
}

func TestLSPDidOpenPublishesDiagnostics(t *testing.T) {
	s := NewServer()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	s.stdout = w

	// Simulate didOpen with a syntax error
	params := DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:  "file:///test.wolf",
			Text: "class Test { func broken( }",
		},
	}
	bParams, _ := json.Marshal(params)

	notif := NotificationMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didOpen",
		Params:  json.RawMessage(bParams),
	}
	msgBytes, _ := json.Marshal(notif)

	go func() {
		s.handleMessage(msgBytes)
		// Small delay to ensure the notification is sent out
		time.Sleep(100 * time.Millisecond)
		w.Close()
	}()

	// Read response
	out, err := ioutil.ReadAll(r)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}

	responseStr := string(out)
	if !strings.Contains(responseStr, "textDocument/publishDiagnostics") {
		t.Fatalf("expected diagnostics notification, got: %s", responseStr)
	}
	if !strings.Contains(responseStr, "file:///test.wolf") {
		t.Fatalf("diagnostics missing file URI, got: %s", responseStr)
	}
}

func TestLSPDidSavePublishesDiagnostics(t *testing.T) {
	s := NewServer()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	s.stdout = w

	// Prime the VFS with DidOpen
	openParams := DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:  "file:///test_save.wolf",
			Text: "class Test { func working() {} }",
		},
	}
	bOpenParams, _ := json.Marshal(openParams)

	openNotif := NotificationMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didOpen",
		Params:  json.RawMessage(bOpenParams),
	}
	bOpenMsg, _ := json.Marshal(openNotif)
	s.handleMessage(bOpenMsg)
	
	// Small delay to let didOpen finish
	time.Sleep(50 * time.Millisecond)

	// Update VFS to broken code using DidChange
	changeParams := DidChangeTextDocumentParams{
		TextDocument: VersionedTextDocumentIdentifier{
			URI: "file:///test_save.wolf",
		},
		ContentChanges: []TextDocumentContentChangeEvent{
			{Text: "class Test { func broken( }"},
		},
	}
	bChangeParams, _ := json.Marshal(changeParams)
	changeNotif := NotificationMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didChange",
		Params:  json.RawMessage(bChangeParams),
	}
	bChangeMsg, _ := json.Marshal(changeNotif)
	s.handleMessage(bChangeMsg)

	// Simulate didSave
	saveParams := DidSaveTextDocumentParams{
		TextDocument: TextDocumentIdentifier{
			URI: "file:///test_save.wolf",
		},
	}
	bSaveParams, _ := json.Marshal(saveParams)

	saveNotif := NotificationMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didSave",
		Params:  json.RawMessage(bSaveParams),
	}
	bSaveMsg, _ := json.Marshal(saveNotif)

	go func() {
		s.handleMessage(bSaveMsg)
		// Small delay to ensure the notification is sent out
		time.Sleep(100 * time.Millisecond)
		w.Close()
	}()

	// Read response
	out, err := ioutil.ReadAll(r)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}

	responseStr := string(out)
	if !strings.Contains(responseStr, "textDocument/publishDiagnostics") {
		t.Fatalf("expected diagnostics notification after save, got: %s", responseStr)
	}
	if !strings.Contains(responseStr, "file:///test_save.wolf") {
		t.Fatalf("diagnostics missing file URI, got: %s", responseStr)
	}
}
