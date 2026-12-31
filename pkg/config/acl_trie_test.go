/*
Copyright 2021 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTrieSearchWithPredicate(t *testing.T) {
	type verbRule struct {
		op     string
		action string
		verbs  []string
	}

	build := func(rules []verbRule) *Trie {
		trie := NewTrie()
		for _, rule := range rules {
			verbAction := make(map[string]string, len(rule.verbs))
			for _, verb := range rule.verbs {
				verbAction[verb] = rule.action
			}
			trie.PutOperationAction(rule.op, &AccessControlListOperationAction{
				OperationAction: rule.action,
				VerbAction:      verbAction,
			})
		}
		return trie
	}
	appliesTo := func(verb string) func(*AccessControlListOperationAction) bool {
		return func(action *AccessControlListOperationAction) bool {
			if _, found := action.VerbAction[verb]; found {
				return true
			}
			_, found := action.VerbAction["*"]
			return found
		}
	}

	type testCase struct {
		name      string
		rules     []verbRule
		operation string
		verb      string
		want      string
	}

	var cases []testCase
	for _, broad := range []string{"/a", "/a/**", "/a/*"} {
		for _, broadFirst := range []bool{true, false} {
			rules := []verbRule{
				{op: "/a/b", action: AllowAccess, verbs: []string{"GET"}},
				{op: broad, action: DenyAccess, verbs: []string{"*"}},
			}
			order := "exact first"
			if broadFirst {
				rules[0], rules[1] = rules[1], rules[0]
				order = "broad first"
			}
			cases = append(cases,
				testCase{name: "broad deny " + broad + " " + order + " POST", rules: rules, operation: "/a/b", verb: "POST", want: DenyAccess},
				testCase{name: "broad deny " + broad + " " + order + " GET", rules: rules, operation: "/a/b", verb: "GET", want: AllowAccess},
			)
		}
	}

	cases = append(cases,
		testCase{name: "exact deny GET broad allow POST exact first POST", operation: "/a/b", verb: "POST", want: AllowAccess, rules: []verbRule{{op: "/a/b", action: DenyAccess, verbs: []string{"GET"}}, {op: "/a/**", action: AllowAccess, verbs: []string{"POST"}}}},
		testCase{name: "exact deny GET broad allow POST broad first POST", operation: "/a/b", verb: "POST", want: AllowAccess, rules: []verbRule{{op: "/a/**", action: AllowAccess, verbs: []string{"POST"}}, {op: "/a/b", action: DenyAccess, verbs: []string{"GET"}}}},
		testCase{name: "star exact allow broad deny POST", operation: "/a/b", verb: "POST", want: AllowAccess, rules: []verbRule{{op: "/a/**", action: DenyAccess, verbs: []string{"*"}}, {op: "/a/b", action: AllowAccess, verbs: []string{"*"}}}},
		testCase{name: "broader allow applies to verb exact deny omits", operation: "/a/b", verb: "POST", want: AllowAccess, rules: []verbRule{{op: "/a/b", action: DenyAccess, verbs: []string{"GET"}}, {op: "/a", action: AllowAccess, verbs: []string{"*"}}}},
		testCase{name: "empty VerbAction exact does not shadow broad deny", operation: "/a/b", verb: "GET", want: DenyAccess, rules: []verbRule{{op: "/a/b", action: AllowAccess}, {op: "/a", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "empty VerbAction exact alone matches nothing", operation: "/a/b", verb: "GET", want: "", rules: []verbRule{{op: "/a/b", action: AllowAccess}}},
		testCase{name: "inapplicable wildcard skipped for next sibling POST", operation: "/a/b", verb: "POST", want: DenyAccess, rules: []verbRule{{op: "/a/*", action: AllowAccess, verbs: []string{"GET"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "applicable wildcard first wins GET", operation: "/a/b", verb: "GET", want: AllowAccess, rules: []verbRule{{op: "/a/*", action: AllowAccess, verbs: []string{"GET"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "applicable broad deny first is not reranked GET", operation: "/a/b", verb: "GET", want: DenyAccess, rules: []verbRule{{op: "/a/**", action: DenyAccess, verbs: []string{"*"}}, {op: "/a/*", action: AllowAccess, verbs: []string{"GET"}}}},
		testCase{name: "inapplicable parent explores descendant POST", operation: "/a/b", verb: "POST", want: DenyAccess, rules: []verbRule{{op: "/a", action: AllowAccess, verbs: []string{"GET"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "applicable parent wins over descendant GET", operation: "/a/b", verb: "GET", want: AllowAccess, rules: []verbRule{{op: "/a", action: AllowAccess, verbs: []string{"GET"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "backtracks past inapplicable partial branch POST", operation: "/ax/b", verb: "POST", want: DenyAccess, rules: []verbRule{{op: "/a*/b", action: AllowAccess, verbs: []string{"GET"}}, {op: "/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "partial branch exact verb GET", operation: "/ax/b", verb: "GET", want: AllowAccess, rules: []verbRule{{op: "/a*/b", action: AllowAccess, verbs: []string{"GET"}}, {op: "/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "dead-end branch preserves greedy walk", operation: "/ax/b", verb: "POST", want: "", rules: []verbRule{{op: "/a*/x", action: AllowAccess, verbs: []string{"*"}}, {op: "/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "dead-end parent branch preserves greedy walk", operation: "/admin/settings", verb: "GET", want: "", rules: []verbRule{{op: "/admin/users", action: DenyAccess, verbs: []string{"*"}}, {op: "/**", action: AllowAccess, verbs: []string{"*"}}}},
		testCase{name: "nil single-stage child preserves greedy walk", operation: "/a", verb: "GET", want: "", rules: []verbRule{{op: "/a/*/x", action: AllowAccess, verbs: []string{"*"}}, {op: "/a/**", action: AllowAccess, verbs: []string{"*"}}}},
		testCase{name: "literal asterisk resolves through wildcard order deny first", operation: "/a/*", verb: "POST", want: DenyAccess, rules: []verbRule{{op: "/a/**", action: DenyAccess, verbs: []string{"*"}}, {op: "/a/*", action: AllowAccess, verbs: []string{"*"}}}},
		testCase{name: "literal asterisk resolves through wildcard order allow first", operation: "/a/*", verb: "POST", want: AllowAccess, rules: []verbRule{{op: "/a/*", action: AllowAccess, verbs: []string{"*"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "literal asterisk nested resolves through wildcard order", operation: "/a/*/c", verb: "POST", want: DenyAccess, rules: []verbRule{{op: "/**", action: DenyAccess, verbs: []string{"*"}}, {op: "/a/*/c", action: AllowAccess, verbs: []string{"*"}}}},
		testCase{name: "inapplicable single-stage child skipped for parent POST", operation: "/a", verb: "POST", want: DenyAccess, rules: []verbRule{{op: "/a/*", action: AllowAccess, verbs: []string{"GET"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "applicable single-stage child for parent GET", operation: "/a", verb: "GET", want: AllowAccess, rules: []verbRule{{op: "/a/*", action: AllowAccess, verbs: []string{"GET"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"*"}}}},
		testCase{name: "no applicable rule returns nil", operation: "/a/b", verb: "POST", want: "", rules: []verbRule{{op: "/a/b", action: AllowAccess, verbs: []string{"GET"}}, {op: "/a/**", action: DenyAccess, verbs: []string{"GET"}}}},
	)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := build(tc.rules).SearchWithPredicate(tc.operation, appliesTo(tc.verb))
			if tc.want == "" {
				assert.Nil(t, got)
				return
			}
			if assert.NotNil(t, got) {
				assert.Equal(t, tc.want, got.OperationAction)
			}
		})
	}

	t.Run("Search and nil predicate consider every rule applicable", func(t *testing.T) {
		trie := build([]verbRule{
			{op: "/a/**", action: DenyAccess, verbs: []string{"*"}},
			{op: "/a/b", action: AllowAccess, verbs: []string{"GET"}},
		})
		assert.Equal(t, AllowAccess, trie.Search("/a/b").OperationAction)
		assert.Equal(t, AllowAccess, trie.SearchWithPredicate("/a/b", nil).OperationAction)
	})

	t.Run("predicate is never called with nil data", func(t *testing.T) {
		trie := build([]verbRule{{op: "/a/b", action: AllowAccess, verbs: []string{"GET"}}})
		got := trie.SearchWithPredicate("/a/b", func(action *AccessControlListOperationAction) bool {
			assert.NotNil(t, action)
			return action != nil && len(action.VerbAction) > 0 && appliesTo("POST")(action)
		})
		assert.Nil(t, got)
	})
}

func TestWildcardMatch(t *testing.T) {
	t.Run("test wildcard in suffix", func(t *testing.T) {
		assert.True(t, isMatch("/ABC", "/A*"))
		assert.True(t, isMatch("/ABC.a", "/A*"))
	})

	t.Run("test wildcard in prefix", func(t *testing.T) {
		assert.True(t, isMatch("/ABC", "/*C"))
		assert.True(t, isMatch("/ABC.a", "/*a"))
	})

	t.Run("test wildcard in the middle", func(t *testing.T) {
		assert.True(t, isMatch("/abcd", "/a*d"))
		assert.True(t, isMatch("/ABC.a", "/AB*.a"))
	})
}

func TestTrieSearchExactRuleWinsOverWildcard(t *testing.T) {
	allow := &AccessControlListOperationAction{
		OperationName:   "/*",
		OperationAction: AllowAccess,
	}
	deny := &AccessControlListOperationAction{
		OperationName:   "/admin",
		OperationAction: DenyAccess,
	}

	t.Run("wildcard inserted before exact", func(t *testing.T) {
		trie := NewTrie()
		trie.PutOperationAction("/*", allow)
		trie.PutOperationAction("/admin", deny)

		result := trie.Search("/admin")
		if assert.NotNil(t, result) {
			assert.Equal(t, DenyAccess, result.OperationAction)
		}
	})

	t.Run("exact inserted before wildcard", func(t *testing.T) {
		trie := NewTrie()
		trie.PutOperationAction("/admin", deny)
		trie.PutOperationAction("/*", allow)

		result := trie.Search("/admin")
		if assert.NotNil(t, result) {
			assert.Equal(t, DenyAccess, result.OperationAction)
		}
	})

	t.Run("wildcard only still matches", func(t *testing.T) {
		trie := NewTrie()
		trie.PutOperationAction("/*", allow)

		result := trie.Search("/other")
		if assert.NotNil(t, result) {
			assert.Equal(t, AllowAccess, result.OperationAction)
		}
	})
}

// TestTrieSearchExactTerminal pins down the interaction between an exact
// rule for the complete operation and the (otherwise unchanged) wildcard
// walk. A terminal exact rule wins regardless of insertion order; where
// there is no terminal exact rule, the master wildcard semantics are
// preserved, including the residual parent-versus-/** specificity.
func TestTrieSearchExactTerminal(t *testing.T) {
	type rule struct {
		operation string
		allow     bool
	}

	tests := []struct {
		name      string
		rules     []rule
		operation string
		allow     bool
	}{
		{
			name:      "nested exact allow beats multi-stage wildcard deny, exact inserted first",
			rules:     []rule{{"/a/b", true}, {"/a/**", false}},
			operation: "/a/b",
			allow:     true,
		},
		{
			name:      "nested exact allow beats multi-stage wildcard deny, wildcard inserted first",
			rules:     []rule{{"/a/**", false}, {"/a/b", true}},
			operation: "/a/b",
			allow:     true,
		},
		{
			name:      "nested exact deny beats multi-stage wildcard allow, exact inserted first",
			rules:     []rule{{"/a/b", false}, {"/a/**", true}},
			operation: "/a/b",
			allow:     false,
		},
		{
			name:      "nested exact deny beats multi-stage wildcard allow, wildcard inserted first",
			rules:     []rule{{"/a/**", true}, {"/a/b", false}},
			operation: "/a/b",
			allow:     false,
		},
		{
			name:      "parent allow does not stop walk to nested exact deny",
			rules:     []rule{{"/a", true}, {"/a/b", false}},
			operation: "/a/b",
			allow:     false,
		},
		{
			name:      "parent deny does not stop walk to nested exact allow",
			rules:     []rule{{"/a", false}, {"/a/b", true}},
			operation: "/a/b",
			allow:     true,
		},
		{
			name:      "parent allow is not an exact rule for a descendant and multi-stage wildcard deny wins",
			rules:     []rule{{"/**", false}, {"/public", true}},
			operation: "/public/secret",
			allow:     false,
		},
		{
			name:      "multi-stage wildcard deny wins over single-stage wildcard allow for the parent itself",
			rules:     []rule{{"/a/**", false}, {"/a/*", true}},
			operation: "/a",
			allow:     false,
		},
		{
			name:      "exact allow beats partial wildcard deny, pattern inserted first",
			rules:     []rule{{"/adm*", false}, {"/admin", true}},
			operation: "/admin",
			allow:     true,
		},
		{
			name:      "exact allow beats partial wildcard deny, exact inserted first",
			rules:     []rule{{"/admin", true}, {"/adm*", false}},
			operation: "/admin",
			allow:     true,
		},
		{
			name:      "wildcard only: single-stage wildcard intermediate does not beat multi-stage wildcard deny",
			rules:     []rule{{"/a/*/c", true}, {"/a/**", false}},
			operation: "/a/b/c",
			allow:     false,
		},
		{
			name:      "parent only rule applies to a descendant",
			rules:     []rule{{"/a", true}},
			operation: "/a/b/c",
			allow:     true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			trie := NewTrie()
			for _, r := range test.rules {
				action := DenyAccess
				if r.allow {
					action = AllowAccess
				}
				trie.PutOperationAction(r.operation, &AccessControlListOperationAction{
					OperationName:   r.operation,
					OperationAction: action,
				})
			}

			result := trie.Search(test.operation)
			if assert.NotNil(t, result) {
				want := DenyAccess
				if test.allow {
					want = AllowAccess
				}
				assert.Equal(t, want, result.OperationAction)
			}
		})
	}
}
