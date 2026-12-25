package service

import "strings"

const (
	xAPIBaseURL = "https://api.x.com"
)

type XUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}
type XTweet struct {
	NoteTweet *struct {
		Text string `json:"text"`
	} `json:"note_tweet,omitempty"`
	References []struct {
		Type string `json:"type"`
	} `json:"referenced_tweets"`
	ID             string `json:"id"`
	Text           string `json:"text"`
	AuthorID       string `json:"author_id"`
	ConversationID string `json:"conversation_id"`
}

// X shortens the top-level text for long posts.
func (t XTweet) mentionText() string {
	if t.NoteTweet != nil && strings.TrimSpace(t.NoteTweet.Text) != "" {
		return t.NoteTweet.Text
	}
	return t.Text
}
