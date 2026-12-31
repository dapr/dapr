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

import "strings"

const (
	SingleStageWildcard = "/*"
	MultiStageWildcard  = "/**"
	Separation          = "/"
)

type Trie struct {
	root *trieNode
}

type trieNode struct {
	Char     string
	Data     *AccessControlListOperationAction
	SubNodes []*trieNode
}

func NewTrie() *Trie {
	return &Trie{
		root: newTrieNode("/", nil),
	}
}

func newTrieNode(char string, data *AccessControlListOperationAction) *trieNode {
	node := &trieNode{
		Char:     char,
		Data:     data,
		SubNodes: nil,
	}
	return node
}

// Search returns the action for operation, considering every rule
// applicable. It is SearchWithPredicate with an always-true predicate.
func (trie *Trie) Search(operation string) *AccessControlListOperationAction {
	return trie.SearchWithPredicate(operation, func(*AccessControlListOperationAction) bool {
		return true
	})
}

// SearchWithPredicate returns the first action for operation for which
// applies reports true, or nil if no matching rule applies. A nil
// predicate considers every rule applicable.
//
// An exact terminal rule wins over wildcard rules regardless of insertion
// order, but only when it applies. When it does not, the wildcard walk
// proceeds in insertion order, skipping rules that do not apply, without
// re-ranking the applicable ones. Backtracking past a branch happens only
// when that branch contained a matching rule rejected by the predicate;
// a branch that simply dead-ends preserves the previous greedy result.
func (trie *Trie) SearchWithPredicate(operation string, applies func(*AccessControlListOperationAction) bool) *AccessControlListOperationAction {
	if applies == nil {
		applies = func(*AccessControlListOperationAction) bool { return true }
	}
	if exact := trie.findExact(operation); exact != nil && applies(exact) {
		return exact
	}
	action, _ := findNodeWithWildcard(trie.root, operation, applies)
	return action
}

// findExact returns the action of the terminal node reached by following
// literal segments only, or nil when there is no such rule. A request
// segment containing '*' can never be a literal segment, because '*'
// only appears in rules as part of a wildcard segment; such requests
// resolve through the ordered wildcard walk instead.
func (trie *Trie) findExact(operation string) *AccessControlListOperationAction {
	node := trie.root
	for index, segment := range strings.Split(operation, Separation) {
		if index == 0 {
			continue
		}
		if strings.Contains(segment, "*") {
			return nil
		}
		node = node.getSubNode(Separation + segment)
		if node == nil {
			return nil
		}
	}
	return node.Data
}

// findNodeWithWildcard walks node's children in insertion order. The
// second return value reports whether a matching rule was skipped
// because the predicate rejected it, which is the only circumstance in
// which the caller may continue with the next sibling.
func findNodeWithWildcard(node *trieNode, operation string, applies func(*AccessControlListOperationAction) bool) (*AccessControlListOperationAction, bool) {
	operationSegment := operation
	isEnd := true
	if index := strings.Index(operation[1:], Separation); index != -1 {
		operationSegment = operation[:index+1]
		isEnd = false
	}
	skipped := false
	for _, subNode := range node.SubNodes {
		if !subNode.matchesSegment(operationSegment, isEnd) {
			continue
		}
		action, branchSkipped := resolveSegment(subNode, operation, applies)
		if action != nil {
			return action, skipped
		}
		if !branchSkipped {
			// This branch dead-ended without the predicate rejecting
			// anything in it, so the greedy walk stops here even if an
			// earlier sibling was skipped.
			return nil, false
		}
		// A matching rule in this branch did not apply, so the walk
		// continues with the next sibling.
		skipped = true
	}
	return nil, skipped
}

// resolveSegment matches one trie segment against the remaining
// operation, recursing into children for the rest of the path.
func resolveSegment(node *trieNode, operation string, applies func(*AccessControlListOperationAction) bool) (*AccessControlListOperationAction, bool) {
	operationSegment := operation
	isEnd := true
	if index := strings.Index(operation[1:], Separation); index != -1 {
		operationSegment = operation[:index+1]
		isEnd = false
	}
	if !node.matchesSegment(operationSegment, isEnd) {
		return nil, false
	}
	if node.Data != nil && applies(node.Data) {
		if isEnd || !strings.HasSuffix(node.Char, SingleStageWildcard) || strings.HasSuffix(node.Char, MultiStageWildcard) {
			return node.Data, false
		}
	}
	skipped := node.Data != nil && !applies(node.Data)
	if isEnd {
		action, childSkipped := searchSingleStageChild(node, applies)
		return action, skipped || childSkipped
	}
	action, childSkipped := findNodeWithWildcard(node, operation[len(operationSegment):], applies)
	return action, skipped || childSkipped
}

// searchSingleStageChild handles a request ending at a node whose own
// rule is absent or inapplicable: a single-stage wildcard child still
// matches the final segment. Children are considered in insertion order
// and inapplicable rules are skipped. A nil-data single-stage child
// dead-ends the walk, preserving the previous greedy result, even when
// an earlier sibling was skipped.
func searchSingleStageChild(node *trieNode, applies func(*AccessControlListOperationAction) bool) (*AccessControlListOperationAction, bool) {
	skipped := false
	for _, subNode := range node.SubNodes {
		if subNode.Char != SingleStageWildcard && subNode.Char != MultiStageWildcard {
			continue
		}
		if subNode.Data == nil {
			return nil, false
		}
		if applies(subNode.Data) {
			return subNode.Data, skipped
		}
		skipped = true
	}
	return nil, skipped
}

// matchesSegment reports whether the node's segment matches the request
// segment, either literally or as a wildcard pattern segment such as
// "/v1/*" or "/**".
func (node *trieNode) matchesSegment(operationSegment string, isEnd bool) bool {
	if node.Char == operationSegment {
		return true
	}
	if node.Char == SingleStageWildcard {
		return isEnd
	}
	return isMatch(operationSegment, node.Char)
}

func (trie *Trie) PutOperationAction(operation string, data *AccessControlListOperationAction) {
	node := trie.root
	operations := strings.Split(operation, Separation)
	for index, element := range operations {
		if index == 0 {
			continue
		}
		subNode := node.getSubNode(Separation + element)
		if subNode == nil {
			var newNode *trieNode
			if index == len(operations)-1 {
				newNode = newTrieNode(Separation+element, data)
			} else {
				newNode = newTrieNode(Separation+element, nil)
			}
			node.addSubNode(newNode)
			node = newNode
		} else if index == len(operations)-1 {
			if subNode.Data == nil {
				subNode.Data = data
			}
		} else {
			node = subNode
		}
	}
}

func (node *trieNode) getSubNode(char string) *trieNode {
	for _, subNode := range node.SubNodes {
		if subNode.Char == char {
			return subNode
		}
	}
	return nil
}

func (node *trieNode) addSubNode(subNode *trieNode) {
	node.SubNodes = append(node.SubNodes, subNode)
}

// Ability to wildcard match using dynamic programming.
func isMatch(target string, patten string) bool {
	tl := len(target)
	pl := len(patten)
	matchResults := make([][]bool, tl+1)
	for i := 0; i <= tl; i++ {
		matchResults[i] = make([]bool, pl+1)
	}
	matchResults[0][0] = true
	for i := 1; i <= pl; i++ {
		if patten[i-1] == '*' {
			matchResults[0][i] = true
		} else {
			break
		}
	}
	for i := 1; i <= tl; i++ {
		for j := 1; j <= pl; j++ {
			if patten[j-1] == '*' {
				matchResults[i][j] = matchResults[i][j-1] || matchResults[i-1][j]
			} else if target[i-1] == patten[j-1] {
				matchResults[i][j] = matchResults[i-1][j-1]
			}
		}
	}
	return matchResults[tl][pl]
}
