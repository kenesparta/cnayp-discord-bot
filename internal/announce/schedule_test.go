package announce

import (
	"testing"
	"time"
)

func TestNextRunIsTheNextSlotInUTC(t *testing.T) {
	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{
			name: "before Sunday's slot",
			now:  time.Date(2026, 8, 23, 18, 59, 59, 0, time.UTC),
			want: time.Date(2026, 8, 23, 19, 0, 0, 0, time.UTC),
		},
		{
			name: "on the slot",
			now:  time.Date(2026, 8, 23, 19, 0, 0, 0, time.UTC),
			want: time.Date(2026, 8, 30, 19, 0, 0, 0, time.UTC),
		},
		{
			name: "after Sunday's slot",
			now:  time.Date(2026, 8, 23, 19, 0, 1, 0, time.UTC),
			want: time.Date(2026, 8, 30, 19, 0, 0, 0, time.UTC),
		},
		{
			name: "across a month boundary",
			now:  time.Date(2026, 8, 31, 23, 59, 0, 0, time.UTC),
			want: time.Date(2026, 9, 6, 19, 0, 0, 0, time.UTC),
		},
		{
			name: "across a year boundary",
			now:  time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC),
			want: time.Date(2027, 1, 3, 19, 0, 0, 0, time.UTC),
		},
		{
			name: "already Monday locally",
			now:  time.Date(2026, 8, 24, 3, 59, 0, 0, time.FixedZone("+09", 9*60*60)),
			want: time.Date(2026, 8, 23, 19, 0, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := nextRun(tt.now)

			if !got.Equal(tt.want) {
				t.Errorf("nextRun(%v) = %v, want %v", tt.now, got, tt.want)
			}
			if !got.After(tt.now) {
				t.Errorf("nextRun(%v) = %v, which is not in the future", tt.now, got)
			}
		})
	}
}
