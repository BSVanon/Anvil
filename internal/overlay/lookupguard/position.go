package lookupguard

import "context"

// Position is the absolute selection offset of the record just accepted by Take.
func (p *Pager) Position() int { return p.seen - 1 }

// RecordPosition associates the next returned formula with its taken position.
func RecordPosition(ctx context.Context, position int) {
	if state, _ := ctx.Value(stateKey{}).(*queryState); state != nil {
		state.positions = append(state.positions, OutputPosition{Cursor: position})
	}
}

func (s *queryState) selectionStart() int {
	if s.applied {
		return 0
	}
	return s.cursor
}

func (s *queryState) position(index int) int {
	if len(s.positions) != 0 {
		return s.positions[index].Cursor
	}
	if s.applied {
		return s.cursor + index
	}
	return index
}
