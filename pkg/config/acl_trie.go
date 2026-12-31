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
// order, but only when it applies: a verb-limited exact rule must not
// shadow a broader rule for a verb it omits. When the exact rule does not
// apply, the wildcard walk runs in the existing insertion order,
// backtracking only past branches whose matching rule does not apply, skipping
// inapplicable data. Applicable rules are not reranked: the first
// applicable rule in that walk still wins.
func (trie *Trie) SearchWithPredicate(operation string, applies func(*AccessControlListOperationAction) bool) *AccessControlListOperationAction {
	if applies == nil {
		applies = func(*AccessControlListOperationAction) bool { return true }
	}
	node := trie.root
	operationParts := strings.Split(operation, Separation)
	
	// An exact rule for the complete operation wins over any wildcard
	// rule, regardless of the order in which the rules were inserted.
	if action := trie.findExact(operationParts); action != nil && applies(action) {
		return action
	}
	
	action, _ := node.findNodeWithWildcard(operationParts, 1, applies)
	return action
}

// findExact walks the literal segments of the complete operation and
// returns the action only when the terminal node carries one. An
// intermediate node never stops the walk, whether or not it carries an
// action for a parent operation, so a nested exact rule is still found
// beneath a parent rule or a nil-Data intermediate.
func (trie *Trie) findExact(operationParts []string) *AccessControlListOperationAction {
	node := trie.root
	for index, char := range operationParts {
		if index == 0 {
			continue
		}
		// A literal * in the request path is not an exact rule segment:
		// wildcard rules must resolve it through the ordered walk below.
		if strings.Contains(char, "*") {
			return nil
		}
		node = findNode(Separation+char, node.SubNodes)
		if node == nil {
			return nil
		}
	}
		return node.Data
}

// findNodeWithWildcard walks node's sub-nodes for operationParts[index]
// in insertion order, backtracking to the next sibling only when a branch's
// matching rule does not apply.
func (node *trieNode) findNodeWithWildcard(operationParts []string, index int, applies func(*AccessControlListOperationAction) bool) (*AccessControlListOperationAction, bool) {
	if index >= len(operationParts) {
		return nil, false
	}
	
		char := Separation + operationParts[index]
		isEnd := index == len(operationParts)-1
		skipped := false
		for _, subNode := range node.SubNodes {
		if !matchesSegment(subNode.Char, char, isEnd) {
			continue
		}
		action, branchSkipped := subNode.resolveSegment(operationParts, index, applies)
		if action != nil {
			return action, skipped
		}
		if !branchSkipped && !skipped {
			// Preserve the previous greedy walk: a branch that simply
			// dead-ends does not fall through to a later sibling. Only a
			// matching rule rejected by the predicate lets the walk
			// continue, so existing default-action results are unchanged.
			return nil, false
		}
		skipped = true
	}
		return nil, skipped

// resolveSegment returns the applicable action reached through node for
// operationParts[index], exploring node's descendants when node's own data
// does not apply (or must not stop the walk), so a broader descendant rule
// can still apply. It returns nil when nothing through node applies,
// letting the caller backtrack to the next sibling.
func (node *trieNode) resolveSegment(operationParts []string, index int, applies func(*AccessControlListOperationAction) bool) (*AccessControlListOperationAction, bool) {
	isEnd := index == len(operationParts)-1
	skipped := node.Data != nil && !applies(node.Data)
	
	if node.Data != nil && applies(node.Data) {
		if isEnd || !strings.HasSuffix(node.Char, SingleStageWildcard) || strings.HasSuffix(node.Char, MultiStageWildcard) {
			return node.Data, false
		}
	}
	
	if isEnd {
		// A /* rule also applies to its parent operation itself.
		action, childSkipped := node.searchSingleStageChild(applies)
		return action, skipped || childSkipped
	}
	action, childSkipped := node.findNodeWithWildcard(operationParts, index+1, applies)
	return action, skipped || childSkipped
}

// searchSingleStageChild returns the first applicable action among the
// sub-nodes matching /* (including /**), in insertion order, skipping
// sub-nodes with no data or inapplicable data.
func (node *trieNode) searchSingleStageChild(applies func(*AccessControlListOperationAction) bool) (*AccessControlListOperationAction, bool) {
	skipped := false
	for _, subNode := range node.SubNodes {
		if !matchesSegment(subNode.Char, SingleStageWildcard, true) {
			continue
		}
		if subNode.Data == nil {
			if !skipped {
				return nil, false
			}
			continue
		}
		if applies(subNode.Data) {
			return subNode.Data, skipped
		}
		skipped = true
	}
	return nil, skipped
}

// matchesSegment reports whether a node segment matches char in the
// wildcard walk, preserving the previous matching rules: literal and
// wildcard-pattern segments match, /** matches any remaining operation,
// and /* matches only the final segment.
func matchesSegment(nodeChar string, char string, isEnd bool) bool {
	switch {
	case nodeChar == char:
		return true
	case nodeChar == SingleStageWildcard:
		return isEnd
	case nodeChar == MultiStageWildcard:
		return true
	default:
		return isMatch(char, nodeChar)
	}
}

func (trie *Trie) PutOperationAction(operation string, data *AccessControlListOperationAction) {
	operationParts := strings.Split(operation, Separation)
	length := len(operationParts)
	
	node := trie.root
	for index, char := range operationParts {
		if index == 0 {
			continue
		}
		char = Separation + char
		
		subNode := findNode(char, node.SubNodes)
		var newNode *trieNode
		if nil == subNode {
			if index == length-1 {
				newNode = newTrieNode(char, data)
				} else {
					newNode = newTrieNode(char, nil)
				}
				
				node.addSubNode(newNode)
				node = newNode
				} else if index == length-1 {
					if subNode.Data == nil {
						subNode.Data = data
					}
					} else {
						node = subNode
					}
				}
			}
			
			func findNode(char string, nodes []*trieNode) *trieNode {
				if nil == nodes || len(nodes) < 1 {
					return nil
				}
				
				for _, node := range nodes {
					if node.Char == char {
						return node
					}
				}
				
				return nil
			}
			
			func (node *trieNode) addSubNode(newNode *trieNode) {
				if nil == node.SubNodes {
					node.SubNodes = []*trieNode{newNode}
					} else {
						node.SubNodes = append(node.SubNodes, newNode)
					}
				}
				
				// Ability to provide '*' wildcard matching
				// '*' can match any string, can be empty, i.e. match zero or any number of characters.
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
