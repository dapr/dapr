package scopes

import (
	"strings"
)

const (
	SubscriptionScopes = "subscriptionScopes"
	PublishingScopes   = "publishingScopes"
	AllowedTopics      = "allowedTopics"
	ProtectedTopics    = "protectedTopics"
	appsSeparator      = ";"
	appSeparator       = "="
	topicSeparator     = ","
)

func findParamInMetadata(param string, metadata map[string]string) (string, bool) {
	param = strings.ToLower(param)

	for name, val := range metadata {
		name = strings.ToLower(name)

		if param == name {
			return val, true
		}
	}

	return "", false
}

// GetScopedTopics returns a list of scoped topics for a given application from a Pub/Sub
// Component properties.
func GetScopedTopics(scope, appID string, metadata map[string]string) []string {
	var (
		existM  = map[string]struct{}{}
		topics  = []string{}
		matched bool
	)

	if val, ok := findParamInMetadata(scope, metadata); ok && val != "" {
		apps := strings.SplitSeq(val, appsSeparator)
		for a := range apps {
			appTopics := strings.Split(a, appSeparator)
			if len(appTopics) < 2 {
				continue
			}

			app := strings.TrimSpace(appTopics[0])
			if app != appID {
				continue
			}
			matched = true

			tempTopics := strings.SplitSeq(appTopics[1], topicSeparator)
			for tempTopic := range tempTopics {
				tempTopic = strings.TrimSpace(tempTopic)
				if tempTopic == "" {
					continue
				}

				if _, ok = existM[tempTopic]; !ok {
					existM[tempTopic] = struct{}{}
					topics = append(topics, tempTopic)
				}
			}
		}
	}

	// "app1=" lists the app with no topics, which denies it every topic.
	// IsOperationAllowed treats an empty list as "no scope", so keep one
	// empty entry that no real topic name can match.
	if matched && len(topics) == 0 {
		return []string{""}
	}

	return topics
}

func getParamTopics(param string, metadata map[string]string) []string {
	var (
		existM = map[string]struct{}{}
		topics = []string{}
	)

	if val, ok := findParamInMetadata(param, metadata); ok && val != "" {
		tempTopics := strings.SplitSeq(val, topicSeparator)
		for tempTopic := range tempTopics {
			tempTopic = strings.TrimSpace(tempTopic)
			if tempTopic == "" {
				continue
			}

			if _, ok = existM[tempTopic]; !ok {
				existM[tempTopic] = struct{}{}
				topics = append(topics, tempTopic)
			}
		}
	}

	return topics
}

// GetAllowedTopics return the all topics list of params allowedTopics.
func GetAllowedTopics(metadata map[string]string) []string {
	return getParamTopics(AllowedTopics, metadata)
}

// GetProtectedTopics returns all topics of param protectedTopics.
func GetProtectedTopics(metadata map[string]string) []string {
	return getParamTopics(ProtectedTopics, metadata)
}
