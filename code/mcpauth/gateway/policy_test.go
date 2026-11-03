package gateway

import "testing"

func TestDecide(t *testing.T) {
	p, err := NewPolicy(append(testRules, Rule{ID: "no-big-refunds",
		Users: []string{"*"}, Agents: []string{"*"},
		Tools: []string{"refunds.refund"}, Deny: true,
		Why: "refunds go through a person this week"})...)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		user, agent, tool string
		allow             bool
		rule              string
	}{
		{"bob@example.com", "support-agent", "refunds.order_lookup", true, "support-lookups"},
		{"bob@example.com", "support-agent", "refunds.refund", false, "no-big-refunds"},
		{"alice@example.com", "billing-agent", "refunds.order_lookup", true, "billing"},
		{"alice@example.com", "billing-agent", "refunds.refund", false, "no-big-refunds"},
		{"bob@example.com", "billing-agent", "refunds.order_lookup", false, ""},
		{"alice@example.com", "billing-agent", "tracker.issue_file", false, ""},
		{"alice@example.com", "billing-agent", "refundsX.refund", false, ""},
	} {
		d := p.Decide(c.user, c.agent, c.tool)
		if d.Allow != c.allow || d.Rule != c.rule {
			t.Errorf("Decide(%s, %s, %s) = %+v, want allow %v by %q",
				c.user, c.agent, c.tool, d, c.allow, c.rule)
		}
	}
	if err := p.Revoke("user", "bob@example.com", "left the company"); err != nil {
		t.Fatal(err)
	}
	if d := p.Decide("bob@example.com", "support-agent",
		"refunds.order_lookup"); d.Allow || d.Why != "revoked: left the company" {
		t.Errorf("after revoking bob: %+v", d)
	}
	p.Restore("user", "bob@example.com")
	if !p.Decide("bob@example.com", "support-agent", "refunds.order_lookup").Allow {
		t.Error("restoring bob didn't restore his agent's access")
	}
	if err := p.Revoke("team", "x", ""); err == nil {
		t.Error("revoked an unknown kind")
	}
	if err := p.Put(Rule{ID: "empty", Users: []string{"*"}}); err == nil {
		t.Error("put a rule that names no agents or tools")
	}
}
