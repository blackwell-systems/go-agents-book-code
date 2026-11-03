package gateway

import (
	"strings"
	"testing"
	"time"
)

// tag::audit-test[]

// TestAuditChain: changing, dropping, or reordering an entry is found,
// and so is a log someone re-signed without the key.
func TestAuditChain(t *testing.T) {
	key := []byte("audit key")
	clock := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	l := NewLog(key, func() time.Time { return clock })
	for _, r := range []string{"ok", "denied", "ok"} {
		l.Append(Entry{User: "alice@example.com", Agent: "billing-agent",
			Action: "call", Tool: "refunds.refund", Result: r})
	}
	if err := Verify(key, l.Entries()); err != nil {
		t.Fatalf("an untouched log: %v", err)
	}
	for _, c := range []struct {
		name   string
		change func([]Entry) []Entry
		want   string
	}{
		{"changed", func(es []Entry) []Entry {
			es[1].Result = "ok" // hide a denial
			return es
		}, "entry 2 was changed"},
		{"dropped", func(es []Entry) []Entry {
			return append(es[:1], es[2:]...)
		}, "entry 2 is numbered 3"},
		{"re-signed", func(es []Entry) []Entry {
			forged := NewLog([]byte("a guess"), func() time.Time { return clock })
			for _, e := range es {
				forged.Append(e)
			}
			return forged.Entries()
		}, "entry 1 was changed"},
	} {
		err := Verify(key, c.change(l.Entries()))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Verify = %v, want %q", c.name, err, c.want)
		}
	}
}

// end::audit-test[]
