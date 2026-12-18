package marketplace

import (
	"strings"
	"testing"
)

func TestAcceptWindowAndBuyer(t *testing.T) {
	const submitted = 1_800_000_000_000
	for _, tt := range []struct {
		buyer, state string
		hasTime      bool
		offset       int64
		refusal      string
	}{
		{"owner", "Submitted", true, 600000, ""},
		{"owner", "Submitted", true, 600001, "Accept window closed"},
		{"other", "Submitted", true, 0, "you are not the buyer"},
		{"owner", "Claimed", false, 0, "Accept needs Submitted"},
		{"owner", "Submitted", false, 0, "Accept needs Submitted"},
	} {
		e := Escrow{Buyer: "owner", State: tt.state, HasSubmittedAt: tt.hasTime, SubmittedAt: submitted}
		err := validateAccept(e, tt.buyer, submitted+tt.offset)
		if tt.refusal == "" {
			if err != nil {
				t.Errorf("on the boundary: %v", err)
			}
		} else if err == nil || !strings.Contains(err.Error(), tt.refusal) {
			t.Errorf("%+v: %v", tt, err)
		}
	}
}
