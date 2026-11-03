package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"sync"
	"time"
)

// tag::entry[]

// An Entry is one line of the audit log: a call the gateway decided,
// or a change an operator made. It records a digest of a call's
// arguments, not the arguments, which may hold what the log shouldn't:
// whoever has the arguments can check them against it.
type Entry struct {
	Seq    int       `json:"seq"`
	Time   time.Time `json:"time"`
	User   string    `json:"user"`
	Agent  string    `json:"agent"`
	Action string    `json:"action"` // call, rule.put, revoke, quarantine, ...
	Tool   string    `json:"tool,omitzero"`
	Args   string    `json:"args,omitzero"` // SHA-256 of the arguments
	Result string    `json:"result"`        // ok, denied, failed, tool error
	Rule   string    `json:"rule,omitzero"` // the rule that decided
	Reason string    `json:"reason,omitzero"`
	Prev   string    `json:"prev"` // the previous entry's Sum
	Sum    string    `json:"sum"`  // HMAC of this entry, Sum left empty
}

// end::entry[]

// A Log is an audit log whose entries are chained: each one's Sum is an
// HMAC over the entry, which includes the Sum before it. Changing,
// dropping, or reordering an entry breaks every Sum after it, and
// without the key nobody can compute new ones. This one keeps entries
// in memory; a real gateway also writes each one, as it is appended, to
// storage the gateway itself can't rewrite.
type Log struct {
	mu      sync.Mutex
	key     []byte
	entries []Entry
	now     func() time.Time
}

// NewLog returns an empty log that signs with key.
func NewLog(key []byte, now func() time.Time) *Log {
	if now == nil {
		now = time.Now
	}
	return &Log{key: key, now: now}
}

// tag::append[]

// Append numbers e, stamps it, chains it to the entry before, and
// adds it to the log.
func (l *Log) Append(e Entry) Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	e.Seq, e.Time = len(l.entries)+1, l.now().UTC()
	if n := len(l.entries); n > 0 {
		e.Prev = l.entries[n-1].Sum
	}
	e.Sum = sign(l.key, e)
	l.entries = append(l.entries, e)
	return e
}

// end::append[]

// Entries returns a copy of the log.
func (l *Log) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry(nil), l.entries...)
}

// tag::verify[]

// Verify checks a log from its first entry: each one's number, its
// link to the one before, and its HMAC. It returns the first entry
// that fails.
func Verify(key []byte, entries []Entry) error {
	prev := ""
	for i, e := range entries {
		switch {
		case e.Seq != i+1:
			return fmt.Errorf("audit: entry %d is numbered %d", i+1, e.Seq)
		case e.Prev != prev:
			return fmt.Errorf("audit: entry %d doesn't follow entry %d", e.Seq, i)
		case !hmac.Equal([]byte(e.Sum), []byte(sign(key, e))):
			return fmt.Errorf("audit: entry %d was changed", e.Seq)
		}
		prev = e.Sum
	}
	return nil
}

// end::verify[]

// sign is the HMAC-SHA256 of e with its Sum empty. Marshaling a struct
// writes its fields in order, so the same entry always gives the same
// bytes.
func sign(key []byte, e Entry) string {
	e.Sum = ""
	b, err := json.Marshal(e)
	if err != nil {
		panic(err) // strings, ints, and a time: can't fail
	}
	m := hmac.New(sha256.New, key)
	m.Write(b)
	return hex.EncodeToString(m.Sum(nil))
}

func digest(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
