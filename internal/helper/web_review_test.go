package helper

import (
	"errors"
	"os"
	"testing"
	"time"

	"stackbridge/internal/config"
	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

func TestWebReviewWarnedApproval(t *testing.T) {
	a, project := testApp(t)
	if err := config.PrivateDir(a.proposalDir()); err != nil {
		t.Fatal(err)
	}
	id := protocol.RandomID()
	proposal := Proposal{
		ID: id, Created: time.Now(),
		Request: protocol.Request{ID: id, Project: project.Name, Action: "propose"},
		Args:    ProposalArgs{Kind: "image", Pattern: "build:local"},
	}
	if err := state.JSON(a.proposalPath(id), proposal); err != nil {
		t.Fatal(err)
	}
	details, err := a.WebReview(id)
	if err != nil || !details.ConfirmAlways {
		t.Fatalf("expected warning confirmation, got %+v, %v", details, err)
	}
	if err := a.DecideWebReview(id, "always", "a", nil, "alex"); !errors.Is(err, ErrReviewConfirmation) {
		t.Fatalf("accepted missing confirmation: %v", err)
	}
	if err := a.DecideWebReview(id, "always", "always", nil, "alex"); err != nil {
		t.Fatal(err)
	}
	if err := a.DecideWebReview(id, "deny", "", nil, "alex"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accepted a second decision: %v", err)
	}
	if err := state.Load(a.proposalPath(id), &proposal); err != nil {
		t.Fatal(err)
	}
	if proposal.Decision != "always" || proposal.Reviewer != "web:alex" {
		t.Fatalf("unexpected stored decision: %s (%s)", proposal.Decision, proposal.Reviewer)
	}
}
