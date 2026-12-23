package scopes

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetAllowedTopics(t *testing.T) {
	allowedTests := []struct {
		Metadata map[string]string
		Target   []string
		Msg      string
	}{
		{
			Metadata: nil,
			Target:   []string{},
			Msg:      "pass",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "topic1,topic2,topic3",
			},
			Target: []string{"topic1", "topic2", "topic3"},
			Msg:    "pass",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "topic1, topic2, topic3",
			},
			Target: []string{"topic1", "topic2", "topic3"},
			Msg:    "pass, include whitespace",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "",
			},
			Target: []string{},
			Msg:    "pass",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "   ",
			},
			Target: []string{},
			Msg:    "pass, whitespace only returns empty list",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "topic1, topic2, ",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, trailing comma does not add empty topic",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "topic1, , topic2",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, consecutive commas do not add empty topic",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "topic1,\n\ttopic2",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, newlines and tabs trimmed",
		},
		{
			Metadata: map[string]string{
				"allowedTopics": "topic1, topic1, topic1", //nolint:dupword
			},
			Target: []string{"topic1"},
			Msg:    "pass, include whitespace and repeated topic",
		},
		{
			Metadata: map[string]string{
				"Allowedtopics": "topic1",
			},
			Target: []string{"topic1"},
			Msg:    "pass, case-insensitive match",
		},
	}
	for _, item := range allowedTests {
		assert.Equal(t, item.Target, GetAllowedTopics(item.Metadata), item.Msg)
	}
}

func TestGetProtectedTopics(t *testing.T) {
	protectedTests := []struct {
		Metadata map[string]string
		Target   []string
		Msg      string
	}{
		{
			Metadata: nil,
			Target:   []string{},
			Msg:      "pass",
		},
		{
			Metadata: map[string]string{},
			Target:   []string{},
			Msg:      "pass",
		},
		{
			Metadata: map[string]string{
				"protectedTopics": "",
			},
			Target: []string{},
			Msg:    "pass",
		},
		{
			Metadata: map[string]string{
				"protectedTopics": "   ",
			},
			Target: []string{},
			Msg:    "pass, whitespace only returns empty list",
		},
		{
			Metadata: map[string]string{
				"protectedTopics": "topic1, topic2, ",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, trailing comma does not add empty topic",
		},
		{
			Metadata: map[string]string{
				"protectedTopics": "topic1,\n\ttopic2",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, newlines and tabs trimmed",
		},
		{
			Metadata: map[string]string{
				"protectedTopics": "topic1,topic2,topic3",
			},
			Target: []string{"topic1", "topic2", "topic3"},
			Msg:    "pass",
		},
		{
			Metadata: map[string]string{
				"protectedTopics": "topic1, topic2, topic3",
			},
			Target: []string{"topic1", "topic2", "topic3"},
			Msg:    "pass, include whitespace",
		},
		{
			Metadata: map[string]string{
				"protectedTopics": "topic1, topic1, topic1", //nolint:dupword
			},
			Target: []string{"topic1"},
			Msg:    "pass, include whitespace and repeated topic",
		},
		{
			Metadata: map[string]string{
				"protectedTOPICS": "topic1",
			},
			Target: []string{"topic1"},
			Msg:    "pass, case-insensitive match",
		},
	}
	for _, item := range protectedTests {
		assert.Equal(t, item.Target, GetProtectedTopics(item.Metadata), item.Msg)
	}
}

func TestGetScopedTopics(t *testing.T) {
	scopedTests := []struct {
		Scope    string
		AppID    string
		Metadata map[string]string
		Target   []string
		Msg      string
	}{
		{
			Scope:    "subscriptionScopes",
			AppID:    "appid1",
			Metadata: map[string]string{},
			Target:   []string{},
			Msg:      "pass",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid2=topic1",
			},
			Target: []string{},
			Msg:    "pass",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=topic1",
			},
			Target: []string{"topic1"},
			Msg:    "pass",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=topic1, topic2",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, include whitespace",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=topic1;appid1=topic2",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, include repeated appid",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=topic1;appid1=topic1",
			},
			Target: []string{"topic1"},
			Msg:    "pass, include repeated appid and topic",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1",
			},
			Target: []string{},
			Msg:    "pass",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid2",
			},
			Target: []string{},
			Msg:    "pass",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1;appid2=topic2",
			},
			Target: []string{},
			Msg:    "pass",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=topic1;appid2",
			},
			Target: []string{"topic1"},
			Msg:    "pass",
		},
		{
			Scope: "subscriptionSCOPES",
			AppID: "appid1",
			Metadata: map[string]string{
				"Subscriptionscopes": "appid1=topic1;appid2",
			},
			Target: []string{"topic1"},
			Msg:    "pass, case-insensitive match",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid2",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=topic1;\n  appid2=topic2",
			},
			Target: []string{"topic2"},
			Msg:    "pass, multiline scopes with newlines and indentation",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=topic1, topic2, ; appid2=topic3",
			},
			Target: []string{"topic1", "topic2"},
			Msg:    "pass, trailing comma does not add empty topic",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=   ; appid2=topic2",
			},
			Target: []string{""},
			Msg:    "pass, blank topic list denies all topics",
		},
		{
			Scope: "subscriptionScopes",
			AppID: "appid1",
			Metadata: map[string]string{
				"subscriptionScopes": "appid1=;appid2=topic2",
			},
			Target: []string{""},
			Msg:    "pass, empty topic list denies all topics",
		},
	}
	for _, item := range scopedTests {
		assert.Equal(t, item.Target, GetScopedTopics(item.Scope, item.AppID, item.Metadata), item.Msg)
	}
}
