package client

import "testing"

func TestSessionIDPrefersClaudeCodesVariable(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "new")
	t.Setenv("CLAUDE_SESSION_ID", "old")
	if SessionID() != "new" {
		t.Fatal(SessionID())
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if SessionID() != "old" {
		t.Fatal(SessionID())
	}
}
