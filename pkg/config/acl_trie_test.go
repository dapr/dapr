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
