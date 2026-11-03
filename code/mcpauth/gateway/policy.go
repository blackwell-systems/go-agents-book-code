package gateway

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

// tag::rule[]

// A Rule allows or denies tools to users and the agents acting for
// them. Users are token subjects, agents are the OAuth client IDs the
// tokens were issued to, and tools are the names the gateway publishes:
// refunds.refund, or refunds.* for every tool of one upstream. "*"
// matches anyone.
type Rule struct {
	ID     string   `json:"id"`
	Users  []string `json:"users"`
	Agents []string `json:"agents"`
	Tools  []string `json:"tools"`
	Deny   bool     `json:"deny,omitzero"`
	Why    string   `json:"why,omitzero"`
}

// end::rule[]

func (r Rule) matches(user, agent, tool string) bool {
	return anyMatch(r.Users, user) && anyMatch(r.Agents, agent) &&
		anyMatch(r.Tools, tool)
}

func anyMatch(patterns []string, s string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			return strings.HasPrefix(s, prefix)
		}
		return p == s
	})
}

// A Decision is the policy's answer for one call, with the rule that
// gave it, for the audit log.
type Decision struct {
	Allow bool
	Rule  string
	Why   string
}

// Policy is the gateway's rules and revocations. It is safe for
// concurrent use; the admin API changes it while calls read it.
type Policy struct {
	mu      sync.RWMutex
	rules   map[string]Rule
	revoked map[string]string // kind:id to why
}

// NewPolicy returns a policy with rules and nothing revoked.
func NewPolicy(rules ...Rule) (*Policy, error) {
	p := &Policy{rules: map[string]Rule{}, revoked: map[string]string{}}
	for _, r := range rules {
		if err := p.Put(r); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// tag::decide[]

// Decide says whether user's agent may call tool. A revocation wins
// over every rule, a deny rule over every allow rule, and with no rule
// that matches, the answer is no: the gateway publishes nothing by
// default.
func (p *Policy) Decide(user, agent, tool string) Decision {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, k := range []string{"user:" + user, "agent:" + agent,
		"tool:" + tool} {
		if why, ok := p.revoked[k]; ok {
			return Decision{Why: "revoked: " + why}
		}
	}
	var allow *Rule
	for _, id := range slices.Sorted(maps.Keys(p.rules)) {
		r := p.rules[id]
		switch {
		case !r.matches(user, agent, tool):
		case r.Deny:
			return Decision{Rule: r.ID, Why: r.Why}
		case allow == nil:
			allow = &r
		}
	}
	if allow == nil {
		return Decision{Why: "no rule allows it"}
	}
	return Decision{Allow: true, Rule: allow.ID, Why: allow.Why}
}

// end::decide[]

// Put adds rule r, or replaces the rule with its ID.
func (p *Policy) Put(r Rule) error {
	switch {
	case r.ID == "" || strings.ContainsAny(r.ID, "/ "):
		return errors.New("policy: a rule needs an ID without slashes or spaces")
	case len(r.Users) == 0 || len(r.Agents) == 0 || len(r.Tools) == 0:
		return errors.New(`policy: a rule names users, agents, and tools ("*" for any)`)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules[r.ID] = r
	return nil
}

// Delete removes the rule with ID id, reporting whether there was one.
func (p *Policy) Delete(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.rules[id]
	delete(p.rules, id)
	return ok
}

// Rules returns the rules, sorted by ID.
func (p *Policy) Rules() []Rule {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var rs []Rule
	for _, id := range slices.Sorted(maps.Keys(p.rules)) {
		rs = append(rs, p.rules[id])
	}
	return rs
}

// Revoke denies everything to a user, an agent, or a tool, by kind:
// "user", "agent", or "tool". The gateway's Revoke also cancels the
// calls already running.
func (p *Policy) Revoke(kind, id, why string) error {
	if err := checkKind(kind); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.revoked[kind+":"+id] = why
	return nil
}

// Restore lifts a revocation, reporting whether there was one.
func (p *Policy) Restore(kind, id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.revoked[kind+":"+id]
	delete(p.revoked, kind+":"+id)
	return ok
}

func checkKind(kind string) error {
	if kind != "user" && kind != "agent" && kind != "tool" {
		return fmt.Errorf("policy: can't revoke a %q: user, agent, or tool", kind)
	}
	return nil
}
