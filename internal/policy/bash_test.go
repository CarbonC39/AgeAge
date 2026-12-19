package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func bashRequest(command string) DispatchRequest {
	args, _ := json.Marshal(map[string]string{"command": command})
	return dispatchRequest("bash", string(args))
}

func TestBashApprovalModes(t *testing.T) {
	for _, tc := range []struct {
		name, mode, command, want string
		rules                     []Rule
	}{
		{name: "safe", mode: "dangerous", command: "git status"},
		{name: "dangerous", mode: "dangerous", command: "git push", want: ApprovalDenied},
		{name: "always", mode: "always", command: "git status", want: ApprovalDenied},
		{name: "never", mode: "never", command: "git push"},
		{name: "deny wildcard", mode: "never", command: "git status", want: PermissionDenied,
			rules: []Rule{{Tool: "bash", Command: "git *", Action: Deny}}},
		{name: "ask wildcard", mode: "dangerous", command: "git status", want: ApprovalDenied,
			rules: []Rule{{Tool: "bash", Command: "git *", Risk: "medium", Action: Ask}}},
		{name: "high risk rule", mode: "never", command: "git push", want: ApprovalDenied,
			rules: []Rule{{Tool: "bash", Risk: "high", Action: Ask}}},
		{name: "exact allow", mode: "always", command: "git status",
			rules: []Rule{{Tool: "bash", Command: "git status", Action: Allow}}},
		{name: "dangerous exact allow", mode: "dangerous", command: "git push",
			rules: []Rule{{Tool: "bash", Command: "git push", Action: Allow}}},
		{name: "deny before exact allow", mode: "dangerous", command: "git push", want: PermissionDenied,
			rules: []Rule{{Tool: "bash", Command: "git *", Action: Deny}, {Tool: "bash", Command: "git push", Action: Allow}}},
		{name: "wildcard allow skipped", mode: "dangerous", command: "git push", want: ApprovalDenied,
			rules: []Rule{{Tool: "bash", Command: "git *", Action: Allow}}},
		{name: "tool-wide allow skipped", mode: "dangerous", command: "git push", want: ApprovalDenied,
			rules: []Rule{{Tool: "bash", Action: Allow}}},
		{name: "extra pattern", mode: "dangerous", command: "env kubectl delete thing", want: ApprovalDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.ConfigDir = t.TempDir()
			cfg.BashApproval, cfg.Rules = tc.mode, tc.rules
			cfg.BashExtraDangerous = []string{"kubectl delete *"}
			req := bashRequest(tc.command)
			req.Unattended, req.Cron = true, true
			_, err := dispatcher(t, cfg, testTool{name: "bash"}).Dispatch(t.Context(), req)
			if tc.want != "" {
				envelope(t, err, tc.want)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBashAlwaysGrant(t *testing.T) {
	cfg := testConfig(t)
	cfg.ConfigDir = t.TempDir()
	cfg.BashApproval = "always"
	cfg.ApprovalTimeout = time.Second
	manager := NewApprovalManager([]string{approver})
	cfg.Approvals = manager
	var cards []ApprovalRequest
	cfg.SendApproval = func(ctx context.Context, req ApprovalRequest) (string, error) {
		cards = append(cards, req)
		eventID := fmt.Sprintf("$card%d", len(cards))
		if !req.AllowAlways {
			return "", errors.New("stop after inspecting dangerous card")
		}
		go func() {
			for ctx.Err() == nil {
				if manager.Resolve(ApprovalReply{
					RoomID: req.RoomID, ThreadID: req.ThreadID, SessionID: req.SessionID,
					SenderID: approver, ReplyToEventID: eventID, Body: "a",
				}) == nil {
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
		return eventID, nil
	}
	d := dispatcher(t, cfg, testTool{name: "bash"})
	run := func(req DispatchRequest) {
		t.Helper()
		if _, err := d.Dispatch(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	safe := bashRequest("git status")
	run(safe)
	run(safe)
	if len(cards) != 1 || !cards[0].AllowAlways || cards[0].CanonicalScope != cards[0].ArgsHash {
		t.Fatalf("safe grant cards = %+v", cards)
	}
	changed := safe
	changed.Args = `{"command":"git status","timeout_seconds":10}`
	run(changed)
	if len(cards) != 2 {
		t.Fatal("grant covered different arguments")
	}
	danger := bashRequest("git push")
	_, err := d.Dispatch(t.Context(), danger)
	envelope(t, err, ApprovalDenied)
	if len(cards) != 3 || cards[2].AllowAlways || !strings.Contains(cards[2].Summary, "flagged:") ||
		!strings.Contains(cards[2].Summary, "destructive git operation or push") {
		t.Fatalf("dangerous card = %+v", cards)
	}
	// Even a grant with the exact scope is ignored for a high-risk action.
	manager.mu.Lock()
	manager.grants[cards[2].grantKey()] = struct{}{}
	manager.mu.Unlock()
	_, err = d.Dispatch(t.Context(), danger)
	envelope(t, err, ApprovalDenied)
	if len(cards) != 4 {
		t.Fatal("dangerous action reused a grant")
	}
	cfg.PolicyVersion = "v2"
	cfg.BashExtraDangerous = []string{"git status"}
	if err := d.UpdatePolicy(cfg); err != nil {
		t.Fatal(err)
	}
	_, err = d.Dispatch(t.Context(), safe)
	envelope(t, err, ApprovalDenied)
	if len(cards) != 5 || cards[4].AllowAlways || !strings.Contains(cards[4].Summary, "extra_dangerous") {
		t.Fatalf("updated policy card = %+v", cards)
	}
}
