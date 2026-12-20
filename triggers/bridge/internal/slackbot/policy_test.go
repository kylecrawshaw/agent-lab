package slackbot

import (
	"strings"
	"testing"
)

func boolPtr(b bool) *bool { return &b }

func TestPolicyForPrefersAgentEntry(t *testing.T) {
	c := &Config{
		Approvers: []string{"UGLOBAL"},
		AgentApprovals: map[string]ApprovalPolicy{
			"kagent/coder": {Approvers: []string{"UCODER"}},
		},
	}
	if got := c.policyFor("kagent/coder").Approvers; len(got) != 1 || got[0] != "UCODER" {
		t.Errorf("agent entry should replace the top-level policy, got %v", got)
	}
	if got := c.policyFor("kagent/other").Approvers; len(got) != 1 || got[0] != "UGLOBAL" {
		t.Errorf("agents without an entry should use the top-level policy, got %v", got)
	}
}

func TestRequesterOKDefaultsToTrue(t *testing.T) {
	if !(ApprovalPolicy{}).requesterOK() {
		t.Error("an unset requesterCanApprove should allow the requester")
	}
	if (ApprovalPolicy{RequesterCanApprove: boolPtr(false)}).requesterOK() {
		t.Error("requesterCanApprove: false should not allow the requester")
	}
}

func TestValidatePolicy(t *testing.T) {
	tests := []struct {
		name    string
		p       ApprovalPolicy
		wantErr string
	}{
		{"empty is fine", ApprovalPolicy{}, ""},
		{"user and group", ApprovalPolicy{Approvers: []string{"U1"}, ApproverGroups: []string{"S1"}}, ""},
		{"blank approver", ApprovalPolicy{Approvers: []string{" "}}, "approvers must be Slack user IDs"},
		{"bad group id", ApprovalPolicy{ApproverGroups: []string{"G1"}}, "user group IDs"},
		{"requester off, nobody else", ApprovalPolicy{RequesterCanApprove: boolPtr(false)}, "needs at least one approver"},
		{"requester off, with approver", ApprovalPolicy{RequesterCanApprove: boolPtr(false), Approvers: []string{"U1"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePolicy("approvals", tt.p)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestWhoMay(t *testing.T) {
	c := &Config{Approvers: []string{"UB", "UA"}, ApproverGroups: []string{"S1"}}
	got := c.whoMay("kagent/x", "UREQ")
	for _, want := range []string{"<@UREQ>, who asked", "<@UA>", "<@UB>", "<!subteam^S1>"} {
		if !strings.Contains(got, want) {
			t.Errorf("whoMay = %q, missing %q", got, want)
		}
	}
	if strings.Index(got, "<@UA>") > strings.Index(got, "<@UB>") {
		t.Errorf("approvers should be listed in sorted order: %q", got)
	}

	none := &Config{RequesterCanApprove: boolPtr(false)}
	if got := none.whoMay("kagent/x", "UREQ"); !strings.Contains(got, "none is configured") {
		t.Errorf("whoMay with nobody allowed = %q", got)
	}
}
