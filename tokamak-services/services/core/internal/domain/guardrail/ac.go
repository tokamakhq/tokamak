package guardrail

// acMachine is an Aho–Corasick automaton over bytes with a fully computed
// transition table, so a scan is one table lookup per input byte however many
// keywords there are. It is the prefilter: one pass over the (ASCII-lowercased)
// text finds which secret rules are worth running and where.
type acMachine struct {
	next [][256]int32
	out  [][]int32 // node -> keyword indexes ending here
	lens []int
}

func newAC(keywords []string) *acMachine {
	m := &acMachine{next: make([][256]int32, 1), out: make([][]int32, 1)}
	for i := range m.next[0] {
		m.next[0][i] = -1
	}
	for k, kw := range keywords {
		m.lens = append(m.lens, len(kw))
		cur := int32(0)
		for i := 0; i < len(kw); i++ {
			c := kw[i]
			if m.next[cur][c] < 0 {
				var row [256]int32
				for j := range row {
					row[j] = -1
				}
				m.next = append(m.next, row)
				m.out = append(m.out, nil)
				m.next[cur][c] = int32(len(m.next) - 1) //nolint:gosec // G115: state count is bounded by the total keyword bytes, far below MaxInt32
			}
			cur = m.next[cur][c]
		}
		m.out[cur] = append(m.out[cur], int32(k))
	}
	// BFS: failure links folded into the transition table.
	fail := make([]int32, len(m.next))
	queue := make([]int32, 0, len(m.next))
	for c := 0; c < 256; c++ {
		if s := m.next[0][c]; s < 0 {
			m.next[0][c] = 0
		} else {
			fail[s] = 0
			queue = append(queue, s)
		}
	}
	for len(queue) > 0 {
		r := queue[0]
		queue = queue[1:]
		for c := 0; c < 256; c++ {
			s := m.next[r][c]
			if s < 0 {
				m.next[r][c] = m.next[fail[r]][c]
				continue
			}
			queue = append(queue, s)
			f := m.next[fail[r]][c]
			fail[s] = f
			m.out[s] = append(m.out[s], m.out[f]...)
		}
	}
	return m
}

// scan calls fn(keywordIndex, endOffset) for every occurrence.
func (m *acMachine) scan(text string, fn func(kw, end int)) {
	if m == nil || len(m.lens) == 0 {
		return
	}
	cur := int32(0)
	for i := 0; i < len(text); i++ {
		cur = m.next[cur][text[i]]
		for _, k := range m.out[cur] {
			fn(int(k), i+1)
		}
	}
}
