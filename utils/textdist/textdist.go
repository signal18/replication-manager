// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package textdist measures how far apart two words are, for the typo tolerance of the assistant
// (Vigie): the core reads a misspelt object of a request ("appllication"), the assistant plugin a
// misspelt word of the documentation before its "I don't know" gate decides. One implementation
// for both: the optimal string alignment distance (Levenshtein where swapping two adjacent letters
// counts as one edit), in runes, with no dependency.
package textdist

// Distance is the number of edits (insert, delete or substitute a rune, swap two adjacent runes)
// from a to b, or max+1 as soon as it is known to be more than max: a bounded search stops early.
func Distance(a, b string, max int) int {
	ra, rb := []rune(a), []rune(b)
	if d := len(ra) - len(rb); d > max || -d > max {
		return max + 1
	}
	prev2 := make([]int, len(rb)+1)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		low := cur[0]
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				v = min(v, prev2[j-2]+1)
			}
			cur[j] = v
			low = min(low, v)
		}
		if low > max {
			return max + 1
		}
		prev2, prev, cur = prev, cur, prev2
	}
	if prev[len(rb)] > max {
		return max + 1
	}
	return prev[len(rb)]
}

// Within reports whether a and b are at most max edits apart.
func Within(a, b string, max int) bool { return Distance(a, b, max) <= max }

// Tolerance is the edits a word of this length may hold and still be read as the word it
// misspells: none under 5 letters (too many short words are one edit apart), one up to 7, two
// from 8.
func Tolerance(word string) int {
	switch n := len([]rune(word)); {
	case n < 5:
		return 0
	case n < 8:
		return 1
	default:
		return 2
	}
}
