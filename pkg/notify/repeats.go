package notify

import (
	"regexp"
	"sync"
	"time"
)

// repeatAfter is how long the same failure is not reported again.
const repeatAfter = 23 * time.Hour

// changingRe matches what differs between two reports of one failure: numbers
// and request IDs.
var changingRe = regexp.MustCompile(`\w*\d\w*`)

// Repeats remembers which failures were reported. The backward upload runs every
// 15 minutes, so one expired session would otherwise mean 96 messages a day.
// The zero value is ready to use.
type Repeats struct {
	mu   sync.Mutex
	sent map[string]report
}

type report struct {
	text string
	at   time.Time
}

// Due reports whether a failure of source has to be reported: it is new, it
// changed, or it was last reported a day ago.
func (r *Repeats) Due(source, text string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, ok := r.sent[source]
	return !ok || last.text != changingRe.ReplaceAllString(text, "") || time.Since(last.at) >= repeatAfter
}

// Sent records a failure that was delivered.
func (r *Repeats) Sent(source, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sent == nil {
		r.sent = make(map[string]report)
	}
	r.sent[source] = report{text: changingRe.ReplaceAllString(text, ""), at: time.Now()}
}

// Clear forgets source after it worked, so its next failure is news again.
func (r *Repeats) Clear(source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sent, source)
}
