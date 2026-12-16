package stopscan

import "testing"

func TestScanner(t *testing.T) {
	tests := []struct {
		name    string
		stops   []string
		pieces  []string
		want    string
		stopped bool
	}{
		{"no stops passes through", nil, []string{"1, 2", ", 3"}, "1, 2, 3", false},
		{"single piece match", []string{"5"}, []string{"1, 2, 3, 4, 5, 6"}, "1, 2, 3, 4, ", true},
		{"match split across pieces", []string{"STOP"}, []string{"abc ST", "OP def"}, "abc ", true},
		{"partial suffix released at flush", []string{"STOP"}, []string{"abc ST"}, "abc ST", false},
		{"earliest of several stops wins", []string{"b", "a"}, []string{"xxab"}, "xx", true},
		{"empty stop ignored", []string{""}, []string{"hello"}, "hello", false},
		{"utf8 stop", []string{"🐱"}, []string{"kočka ", "🐱 mňau"}, "kočka ", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(tt.stops)
			var got string
			stopped := false
			for _, p := range tt.pieces {
				out, hit := s.Push(p)
				got += out
				if hit {
					stopped = true
					break
				}
			}
			if !stopped {
				got += s.Flush()
			}
			if got != tt.want || stopped != tt.stopped {
				t.Fatalf("got %q stopped=%v, want %q stopped=%v", got, stopped, tt.want, tt.stopped)
			}
		})
	}
}
