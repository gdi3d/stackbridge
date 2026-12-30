package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"stackbridge/internal/protocol"
	"stackbridge/internal/state"
)

type ReviewItem struct {
	ID, Project, Kind string
	Created           time.Time
}

type ReviewDetails struct {
	ReviewItem
	Text            string
	Permissions     []string
	ConfirmAlways   bool
	ApprovalBlocked bool
}

func reviewItem(p Proposal) ReviewItem {
	kind := p.Args.Kind
	switch {
	case p.Compose != nil:
		kind = "compose"
	case p.EnableJob != "":
		kind = "enable job"
	}
	return ReviewItem{p.ID, p.Request.Project, kind, p.Created}
}

func (a App) PendingReviews() ([]ReviewItem, error) {
	proposals, err := a.proposals()
	if err != nil {
		return nil, err
	}
	items := make([]ReviewItem, 0)
	for _, p := range proposals {
		if pending(p) {
			items = append(items, reviewItem(p))
		}
	}
	return items, nil
}

func (a App) pendingReview(id string) (Proposal, error) {
	var p Proposal
	if !protocol.ID.MatchString(id) {
		return p, os.ErrNotExist
	}
	if err := state.Load(a.proposalPath(id), &p); err != nil {
		return p, err
	}
	if !pending(p) {
		return p, os.ErrNotExist
	}
	return p, nil
}

func (a App) WebReview(id string) (ReviewDetails, error) {
	p, err := a.pendingReview(id)
	if err != nil {
		return ReviewDetails{}, err
	}
	return a.reviewDetails(p)
}

func (a App) reviewDetails(p Proposal) (ReviewDetails, error) {
	details := ReviewDetails{ReviewItem: reviewItem(p)}
	var text strings.Builder
	switch {
	case p.Compose != nil:
		if err := a.displayComposeReview(&text, p, true); err != nil {
			return details, err
		}
		for _, exception := range p.Compose.Exceptions {
			label := "Allow permission"
			if exception.Danger() {
				label = "DANGER — accept risk and allow"
			}
			details.Permissions = append(details.Permissions, fmt.Sprintf("%s: %s · %s · %s",
				label, protocol.Clean(exception.Service), protocol.Clean(exception.Field), protocol.Clean(exception.Value)))
		}
	case p.EnableJob != "":
		if err := a.displayJobEnable(&text, p); errors.Is(err, errJobChanged) {
			details.ApprovalBlocked = true
			text.WriteString("The job changed since it was requested. Ask the agent to retry.")
		} else if err != nil {
			return details, err
		}
	default:
		project, err := a.Config.Project(p.Request.Project)
		if err != nil {
			return details, err
		}
		args := p.Args
		envKeys := sortedKeys(args.Env)
		args.Env = nil
		display, err := json.MarshalIndent(args, "", "  ")
		if err != nil {
			return details, err
		}
		fmt.Fprintf(&text, "%s\nAgent-supplied reason: %q\n", display, protocol.Clean(p.Request.Reason))
		if len(envKeys) > 0 {
			fmt.Fprintf(&text, "Environment keys: %s\n", tomlStrings(envKeys))
		}
		warnings := Warnings(p.Args, project)
		for _, warning := range warnings {
			fmt.Fprintln(&text, "Warning:", protocol.Clean(warning))
		}
		details.ConfirmAlways = len(warnings) > 0
	}
	details.Text = strings.TrimSpace(text.String())
	return details, nil
}

var ErrReviewConfirmation = errors.New("invalid decision or missing review confirmation")

func (a App) DecideWebReview(id, choice, confirmation string, permissions []string, user string) error {
	p, err := a.pendingReview(id)
	if err != nil {
		return err
	}
	switch choice {
	case "deny":
	case "once", "always":
		if choice == "once" && (p.Compose != nil || p.EnableJob != "") {
			return ErrReviewConfirmation
		}
		details, err := a.reviewDetails(p)
		if err != nil {
			return err
		}
		if details.ApprovalBlocked || !slices.Equal(permissions, details.Permissions) ||
			choice == "always" && details.ConfirmAlways && reviewChoice(confirmation, true) != "always" {
			return ErrReviewConfirmation
		}
	default:
		return ErrReviewConfirmation
	}
	return a.recordDecision(id, choice, "web:"+user)
}
