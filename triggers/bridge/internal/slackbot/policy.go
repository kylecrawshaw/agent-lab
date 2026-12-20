package slackbot

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ApprovalPolicy says who, besides the person who asked, may approve or
// reject an agent's tool calls, answer its questions and stop its runs.
type ApprovalPolicy struct {
	// Approvers are Slack user IDs.
	Approvers []string `json:"approvers"`
	// ApproverGroups are Slack user group IDs (S0123...). Membership is read
	// from Slack at each click (needs the usergroups:read scope).
	ApproverGroups []string `json:"approverGroups"`
	// RequesterCanApprove lets the person who started a run decide (default true).
	RequesterCanApprove *bool `json:"requesterCanApprove"`
}

// policyFor returns the policy for an agent: its agentApprovals entry when
// one is set, else the top-level approvers, approverGroups and
// requesterCanApprove.
func (c *Config) policyFor(agent string) ApprovalPolicy {
	if p, ok := c.AgentApprovals[agent]; ok {
		return p
	}
	return ApprovalPolicy{Approvers: c.Approvers, ApproverGroups: c.ApproverGroups, RequesterCanApprove: c.RequesterCanApprove}
}

func (p ApprovalPolicy) requesterOK() bool {
	return p.RequesterCanApprove == nil || *p.RequesterCanApprove
}

func validatePolicy(field string, p ApprovalPolicy) error {
	for _, u := range p.Approvers {
		if strings.TrimSpace(u) == "" {
			return fmt.Errorf("%s: approvers must be Slack user IDs, not empty strings", field)
		}
	}
	for _, g := range p.ApproverGroups {
		if !strings.HasPrefix(g, "S") {
			return fmt.Errorf("%s: approverGroups must be Slack user group IDs (S...), got %q", field, g)
		}
	}
	if !p.requesterOK() && len(p.Approvers) == 0 && len(p.ApproverGroups) == 0 {
		return fmt.Errorf("%s: requesterCanApprove: false needs at least one approver or approver group", field)
	}
	return nil
}

// allowed reports whether user may decide a run of agent that requester
// started. A run with no requester can only be decided by the fallback owner.
func (h *Handler) allowed(ctx context.Context, agent, requester, user string) bool {
	if user == "" {
		return false
	}
	if requester == "" {
		return h.Config.FallbackOwner != "" && user == h.Config.FallbackOwner
	}
	p := h.Config.policyFor(agent)
	if user == requester && p.requesterOK() {
		return true
	}
	for _, u := range p.Approvers {
		if u == user {
			return true
		}
	}
	for _, g := range p.ApproverGroups {
		if h.inGroup(ctx, g, user) {
			return true
		}
	}
	return false
}

// inGroup reads a Slack user group's members. It fails closed: a group that
// can't be read lets nobody in.
func (h *Handler) inGroup(ctx context.Context, group, user string) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	members, err := h.Slack.GroupMembers(ctx, group)
	if err != nil {
		h.slackWarn("user group", group, err)
		return false
	}
	for _, m := range members {
		if m == user {
			return true
		}
	}
	return false
}

// whoMay names who may decide a run, for a refusal.
func (c *Config) whoMay(agent, requester string) string {
	if requester == "" {
		return c.approverText("")
	}
	p := c.policyFor(agent)
	var who []string
	if p.requesterOK() {
		who = append(who, fmt.Sprintf("<@%s>, who asked", requester))
	}
	approvers := append([]string(nil), p.Approvers...)
	sort.Strings(approvers)
	for _, u := range approvers {
		who = append(who, "<@"+u+">")
	}
	for _, g := range p.ApproverGroups {
		who = append(who, "<!subteam^"+g+">")
	}
	if len(who) == 0 {
		return "an approver, and none is configured"
	}
	return strings.Join(who, " or ")
}
