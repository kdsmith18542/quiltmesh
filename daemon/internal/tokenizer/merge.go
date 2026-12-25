package tokenizer

import "container/heap"

// mergeStep is a pair that may be joined: left is the index of its first symbol
// and size the bytes of both, which tells whether either changed since.
type mergeStep struct{ rank, left, size int }

type mergeQueue []mergeStep

func (q mergeQueue) Len() int { return len(q) }
func (q mergeQueue) Less(i, j int) bool {
	return q[i].rank < q[j].rank || q[i].rank == q[j].rank && q[i].left < q[j].left
}
func (q mergeQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *mergeQueue) Push(x any)   { *q = append(*q, x.(mergeStep)) }
func (q *mergeQueue) Pop() any {
	old := *q
	x := old[len(old)-1]
	*q = old[:len(old)-1]
	return x
}

// merge joins neighbouring symbols, the lowest-ranked pair first and the
// leftmost of equals, until no pair has a rank. It reuses symbols.
func (t *Tokenizer) merge(symbols []string) []string {
	if len(symbols) < 2 {
		return symbols
	}
	prev, next := make([]int, len(symbols)), make([]int, len(symbols))
	for i := range symbols {
		prev[i], next[i] = i-1, i+1
	}
	q := make(mergeQueue, 0, len(symbols))
	step := func(left int) (mergeStep, bool) {
		if left < 0 || next[left] >= len(symbols) {
			return mergeStep{}, false
		}
		a, b := symbols[left], symbols[next[left]]
		rank, ok := t.ranks[mergePair{a: a, b: b}]
		return mergeStep{rank: rank, left: left, size: len(a) + len(b)}, ok
	}
	for i := range symbols {
		if s, ok := step(i); ok {
			q = append(q, s)
		}
	}
	heap.Init(&q)
	for len(q) > 0 {
		s := heap.Pop(&q).(mergeStep)
		// A symbol that was joined to its left is empty and never matches.
		if now, ok := step(s.left); !ok || symbols[s.left] == "" || now != s {
			continue
		}
		right := next[s.left]
		symbols[s.left] += symbols[right]
		symbols[right] = ""
		next[s.left] = next[right]
		if next[right] < len(symbols) {
			prev[next[right]] = s.left
		}
		for _, left := range []int{prev[s.left], s.left} {
			if n, ok := step(left); ok {
				heap.Push(&q, n)
			}
		}
	}
	out := symbols[:0]
	for _, s := range symbols {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
