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
