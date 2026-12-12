package lsp

import (
	"testing"
)

func TestLSPInit(t *testing.T) {
	s := NewServer()
	h := s.handler

	params := InitializeParams{
		ProcessID: 1234,
		RootURI:   "file:///test",
	}

	res := h.Initialize(params)
	if res.Capabilities.TextDocumentSync != TextDocumentSyncKindFull {
		t.Errorf("Expected TextDocumentSyncKindFull, got %v", res.Capabilities.TextDocumentSync)
	}
}

func TestLSPDidChange(t *testing.T) {
	s := NewServer()
	h := s.handler

	params := DidChangeTextDocumentParams{
		TextDocument: VersionedTextDocumentIdentifier{
			URI: "file:///test.wolf",
		},
		ContentChanges: []TextDocumentContentChangeEvent{
			{Text: "class Test {}"},
		},
	}

	h.DidChange(params)

	if h.vfs["/test.wolf"] != "class Test {}" {
		t.Errorf("Expected VFS to have content 'class Test {}', got '%v'", h.vfs["/test.wolf"])
	}
}

func TestSplitFunc(t *testing.T) {
	data := []byte("Content-Length: 46\r\n\r\n{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}")

	adv, token, err := splitFunc(data, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if adv != len(data) {
		t.Errorf("expected advance %d, got %d", len(data), adv)
	}

	expectedToken := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\"}"
	if string(token) != expectedToken {
		t.Errorf("expected token '%s', got '%s'", expectedToken, string(token))
	}
}

func TestCompletion_UserSymbols(t *testing.T) {
	s := NewServer()
	h := s.handler

	h.DidChange(DidChangeTextDocumentParams{
		TextDocument: VersionedTextDocumentIdentifier{
			URI: "file:///test.wolf",
		},
		ContentChanges: []TextDocumentContentChangeEvent{
			{Text: "class MyClass {}\nfunc myFunc() {}\n$myVar = 1"},
		},
	})

	// Wait for the async parsing to complete, or just force it synchronously for the test
	h.checkFile("/test.wolf", "class MyClass {}\nfunc myFunc() {}\n$myVar = 1")

	list := h.Completion(CompletionParams{
		TextDocumentPositionParams: TextDocumentPositionParams{
			TextDocument: TextDocumentIdentifier{URI: "file:///test.wolf"},
			Position:     Position{Line: 3, Character: 0},
		},
	})

	foundClass := false
	foundFunc := false
	foundVar := false

	for _, item := range list.Items {
		if item.Label == "MyClass" && item.Kind == CompletionItemKindClass {
			foundClass = true
		}
		if item.Label == "myFunc" && item.Kind == CompletionItemKindFunction {
			foundFunc = true
		}
		if item.Label == "$myVar" && item.Kind == CompletionItemKindVariable {
			foundVar = true
		}
	}

	if !foundClass {
		t.Errorf("expected to find MyClass in completions")
	}
	if !foundFunc {
		t.Errorf("expected to find myFunc in completions")
	}
	if !foundVar {
		t.Errorf("expected to find $myVar in completions")
	}
}
