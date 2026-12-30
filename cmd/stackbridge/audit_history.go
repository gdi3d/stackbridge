package main

import (
	"cmp"
	"container/list"
	"fmt"
	"io"
	"slices"
	"strings"

	"stackbridge/internal/activity"
)

type auditBlock struct {
	id, heading, arguments, refusal string
	steps                           []string
	finished                        bool
	sequence                        int
}

type auditHistory struct {
	limit int
	order list.List
	byID  map[string]*list.Element
	out   io.Writer
	next  int
}

func refusalSummary(event map[string]any) string {
	entries, _ := event["refusals"].([]any)
	var details []string
	for _, entry := range entries {
		fields, _ := entry.(map[string]any)
		rule := activity.Text(fields, "rule")
		if rule == "no-build-log" {
			rule = "No build logs captured yet"
		} else {
			rule = strings.ReplaceAll(rule, "-", " ")
		}
		if rule != "" && !slices.Contains(details, rule) {
			details = append(details, rule)
		}
	}
	return strings.Join(details, ", ")
}

// add groups historical events by ID and returns a standalone live update.
// The bound applies to groups, so a busy launch doesn't push out other requests.
func (h *auditHistory) add(event map[string]any) string {
	name, id := activity.Text(event, "event"), activity.Text(event, "id")
	switch name {
	case "request", "progress", "refusal", "result":
	case "proposal-created", "review-decision":
		if id == "" {
			line := formatAudit(event, false, h.out)
			h.insert(&auditBlock{heading: line})
			return line
		}
	default:
		line := formatAudit(event, false, h.out)
		if line != "" {
			h.insert(&auditBlock{heading: line})
		}
		return line
	}
	var block *auditBlock
	if element := h.byID[id]; id != "" && element != nil {
		block = element.Value.(*auditBlock)
		h.order.MoveToBack(element)
	} else {
		block = &auditBlock{id: id, heading: activity.Time(event) + "  " + activity.Subject(event)}
		h.insert(block)
	}
	switch name {
	case "request":
		block.heading = activity.Heading(h.out, event, "→")
		block.arguments = activity.Arguments(event)
		if block.arguments != "" {
			return block.heading + "\n" + block.arguments
		}
		return block.heading
	case "progress":
		step := activity.Progress(h.out, activity.Text(event, "step"))
		block.steps = append(block.steps, activity.Indent+step)
		return activity.Time(event) + "  " + activity.Subject(event) + " — " + step
	case "refusal":
		block.refusal = refusalSummary(event)
		return "" // Show this once, as part of the final result or a legacy block.
	case "result":
		step := activity.Outcome(h.out, event, block.refusal)
		block.steps = append(block.steps, activity.Indent+step)
		block.finished, block.refusal = true, ""
		return activity.Time(event) + "  " + activity.Subject(event) + " — " + step
	case "proposal-created", "review-decision":
		step := activity.Paint(h.out, "⚠ Review requested", "33")
		if name == "review-decision" {
			step = "Review decision: " + activity.Text(event, "decision")
		}
		block.steps = append(block.steps, activity.Indent+step)
		return activity.Time(event) + "  " + activity.Subject(event) + " — " + step
	}
	return ""
}

func (h *auditHistory) insert(block *auditBlock) {
	if h.byID == nil {
		h.byID = make(map[string]*list.Element)
	}
	block.sequence = h.next
	h.next++
	element := h.order.PushBack(block)
	if block.id != "" {
		h.byID[block.id] = element
	}
	// Keep one block for live formatting even when --tail=0.
	if h.order.Len() > max(h.limit, 1) {
		first := h.order.Front()
		delete(h.byID, first.Value.(*auditBlock).id)
		h.order.Remove(first)
	}
}

func (h *auditHistory) print() {
	if h.limit == 0 {
		return
	}
	var blocks []*auditBlock
	for element := h.order.Front(); element != nil; element = element.Next() {
		blocks = append(blocks, element.Value.(*auditBlock))
	}
	// Select by latest activity but show the selected requests in their
	// original order, even when a short request finishes during a long one.
	slices.SortFunc(blocks, func(a, b *auditBlock) int { return cmp.Compare(a.sequence, b.sequence) })
	for i, block := range blocks {
		fmt.Fprintln(h.out, block.heading)
		if block.arguments != "" {
			fmt.Fprintln(h.out, block.arguments)
		}
		for _, line := range block.steps {
			fmt.Fprintln(h.out, line)
		}
		if !block.finished && block.refusal != "" {
			fmt.Fprintln(h.out, activity.Indent+activity.Paint(h.out, "✗ Refused", "31")+" — "+block.refusal)
		}
		if i+1 < len(blocks) {
			fmt.Fprintln(h.out)
		}
	}
}
