// Package stopscan finds stop strings in streamed model text.
package stopscan

import "strings"

// Scanner mirrors llmtui's internal/provider/embedded.StopScanner: it
// holds back the longest suffix that could still grow into a stop string.
type Scanner struct {
	stops []string
	held  string
}

func New(stops []string) *Scanner {
	s := &Scanner{}
	for _, stop := range stops {
		if stop != "" {
			s.stops = append(s.stops, stop)
		}
	}
	return s
}

// Push returns text that is safe to emit and whether a stop string matched
// (text is then cut immediately before it).
func (s *Scanner) Push(text string) (string, bool) {
	if len(s.stops) == 0 {
		return text, false
	}
	buf := s.held + text
	s.held = ""
	first := -1
	for _, stop := range s.stops {
		if i := strings.Index(buf, stop); i >= 0 && (first < 0 || i < first) {
			first = i
		}
	}
	if first >= 0 {
		return buf[:first], true
	}
	keep := 0
	for _, stop := range s.stops {
		for n := min(len(stop)-1, len(buf)); n > keep; n-- {
			if strings.HasSuffix(buf, stop[:n]) {
				keep = n
				break
			}
		}
	}
	s.held = buf[len(buf)-keep:]
	return buf[:len(buf)-keep], false
}

// Flush releases held-back text at the end of the stream.
func (s *Scanner) Flush() string {
	out := s.held
	s.held = ""
	return out
}
