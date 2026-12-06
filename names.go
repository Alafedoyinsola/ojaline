package main

import (
	"fmt"
	"strings"
)

// Speech recognition mangles names ("Mama Ngozi" can arrive as "mama gozi"
// or "Ngozi"), so customer lookup is forgiving but never guesses between two
// people: one match is used, several are listed back to the caller.

// titles are words that say how to address someone, not who they are.
var titles = map[string]bool{
	"mama": true, "baba": true, "iya": true, "papa": true, "oga": true, "madam": true, "mummy": true, "daddy": true,
	"aunty": true, "auntie": true, "uncle": true, "mr": true, "mrs": true, "miss": true, "alhaji": true, "alhaja": true,
	"chief": true, "brother": true, "sister": true, "bros": true, "sis": true, "customer": true,
}

func nameWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
}

// matchCustomers returns the customers a spoken name could mean.
func matchCustomers(cs []Customer, query string) []Customer {
	q := nameWords(query)
	if len(q) == 0 {
		return nil
	}
	joined := strings.Join(q, "-")
	// An exact handle or full name always wins.
	for _, c := range cs {
		if c.Handle == joined || strings.Join(nameWords(c.Name), "-") == joined {
			return []Customer{c}
		}
	}
	var qTitles, qNames []string
	for _, w := range q {
		if titles[w] {
			qTitles = append(qTitles, w)
		} else {
			qNames = append(qNames, w)
		}
	}
	var out []Customer
	for _, c := range cs {
		words := nameWords(c.Name + " " + strings.ReplaceAll(c.Handle, "-", " "))
		if customerMatches(words, qTitles, qNames) {
			out = append(out, c)
		}
	}
	// "Mama N" prefers customers actually called Mama over untitled ones.
	if len(qTitles) > 0 {
		var titled []Customer
		for _, c := range out {
			w := nameWords(c.Name)
			all := true
			for _, t := range qTitles {
				all = all && contains(w, t)
			}
			if all {
				titled = append(titled, c)
			}
		}
		if len(titled) > 0 {
			out = titled
		}
	}
	return out
}

func customerMatches(words, qTitles, qNames []string) bool {
	var cTitles, cNames []string
	for _, w := range words {
		if titles[w] {
			cTitles = append(cTitles, w)
		} else {
			cNames = append(cNames, w)
		}
	}
	// If the caller said a title, the customer must carry it ("Mama N" is
	// not "Baba Ngozi").
	for _, t := range qTitles {
		if len(cTitles) > 0 && !contains(cTitles, t) {
			return false
		}
	}
	if len(qNames) == 0 {
		return false // a title alone ("Mama") names nobody
	}
	for _, qn := range qNames {
		ok := false
		for _, cn := range cNames {
			if nameClose(qn, cn) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// nameClose allows an initial ("N"), and the small misspellings speech
// recognition makes, scaled to the word's length.
func nameClose(q, c string) bool {
	if q == c {
		return true
	}
	if len(q) == 1 {
		return c[0] == q[0]
	}
	max := 0
	switch {
	case len(c) >= 7:
		max = 2
	case len(c) >= 4:
		max = 1
	}
	if len(q) >= 4 && (strings.HasPrefix(c, q) || strings.HasSuffix(c, q)) {
		return true // "gozi" for "ngozi"
	}
	return editDistance(q, c) <= max
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// describeNames lists customers for a spoken question: "Mama Ngozi or Ngozi Okafor".
func describeNames(cs []Customer) string {
	var names []string
	for _, c := range cs {
		names = append(names, fmt.Sprintf("%s (%s)", c.Name, c.Handle))
	}
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}
