package runner

import (
	"context"
	"fmt"

	"github.com/IlanEiland1/gitloop/internal/state"
)

// announceDecisions prints each decision waiting to be claimed in this domain, once
// per process. One that is released later has been seen, and isn't printed again.
func (p *Pool) announceDecisions(ctx context.Context) error {
	open, err := p.Client.ListIssues(ctx, []string{state.LabelDecision, state.StatusOpen, state.DomainLabel(p.Domain)}, "open")
	if err != nil {
		return fmt.Errorf("list open decisions: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, iss := range open {
		if p.announced[iss.Number] {
			continue
		}
		p.announced[iss.Number] = true
		line := fmt.Sprintf("[listener] #%d OPEN DECISION domain:%s %s", iss.Number, p.Domain, iss.Title)
		if m, ok := state.ParseMeta(iss.Body); ok && m.Parent != 0 {
			line += fmt.Sprintf(" (Delegated from #%d)", m.Parent)
		}
		p.Logf("%s", line)
	}
	return nil
}
