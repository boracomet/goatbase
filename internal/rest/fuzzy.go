package rest

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// fuzzyBest finds the entry most like query, the way the FuzzySet library
// scores it: trigram (then bigram) cosine, re-ranked by edit distance.
func fuzzyBest(entries []string, query string, minScore float64) (best string, score float64) {
	q := strings.ToLower(query)
	seen := map[string]string{}
	var keys []string
	for _, e := range entries {
		k := strings.ToLower(e)
		if _, dup := seen[k]; !dup {
			seen[k] = e
			keys = append(keys, k)
		}
	}
	if e, ok := seen[q]; ok {
		return e, 1
	}
	type hit struct {
		key   string
		score float64
	}
	for size := 3; size >= 2; size-- {
		qg, qn := grams(q, size)
		var hits []hit
		for _, k := range keys {
			g, n := grams(k, size)
			dot := 0
			for s, c := range qg {
				dot += c * g[s]
			}
			if dot > 0 {
				hits = append(hits, hit{k, float64(dot) / (qn * n)})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
		hits = hits[:min(len(hits), 50)]
		for i, h := range hits {
			a, b := []rune(h.key), []rune(q)
			hits[i].score = 1 - float64(levenshtein(a, b))/float64(max(len(a), len(b)))
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
		if len(hits) > 0 && hits[0].score >= minScore {
			return seen[hits[0].key], hits[0].score
		}
	}
	return "", 0
}

func grams(s string, size int) (map[string]int, float64) {
	r := []rune{'-'}
	for _, c := range s {
		if unicode.IsLetter(c) || unicode.IsNumber(c) || c == ' ' || c == ',' {
			r = append(r, c)
		}
	}
	r = append(r, '-')
	for len(r) < size {
		r = append(r, '-')
	}
	out := map[string]int{}
	for i := 0; i+size <= len(r); i++ {
		out[string(r[i:i+size])]++
	}
	sum := 0
	for _, n := range out {
		sum += n * n
	}
	return out, math.Sqrt(float64(sum))
}

func levenshtein(a, b []rune) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range a {
		prev := row[0]
		row[0] = i + 1
		for j := range b {
			cost := prev
			if a[i] != b[j] {
				cost++
			}
			prev = row[j+1]
			row[j+1] = min(cost, row[j+1]+1, row[j]+1)
		}
	}
	return row[len(b)]
}
