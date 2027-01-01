package lookupguard

// SkipBeforeCursor advances an already examined position without reading its record.
func (p *Pager) SkipBeforeCursor() bool {
	if p.seen >= p.cursor {
		return false
	}
	p.Skip()
	return true
}

// Skip consumes the current position without using a page slot.
func (p *Pager) Skip() { p.seen++ }

// Cut ends the page at the next unexamined position.
func (p *Pager) Cut() {
	if p.state != nil {
		p.state.truncated = true
		p.state.next = p.seen
	}
}
