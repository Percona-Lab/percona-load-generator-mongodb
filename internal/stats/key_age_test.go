package stats

import (
	"testing"
	"time"
)

func TestRecordKeyAgeCountsThresholds(t *testing.T) {
	c := &Collector{}
	day := 24 * time.Hour
	for _, age := range []time.Duration{0, 10 * day, 40 * day, 100 * day, 400 * day} {
		c.RecordKeyAge(age)
	}
	s := c.KeyAges()
	if s.Total != 5 || s.Over != [3]uint64{3, 2, 1} {
		t.Fatalf("snapshot = %+v, want total 5, over 30/90/365 days = 3/2/1", s)
	}
	if s.Share(0) != 0.6 || ThresholdLabel(2) != "365 days" {
		t.Fatalf("share = %v, label = %q", s.Share(0), ThresholdLabel(2))
	}
	var nilC *Collector
	nilC.RecordKeyAge(day)
	if nilC.KeyAges().Total != 0 {
		t.Fatal("nil collector counted")
	}
}
