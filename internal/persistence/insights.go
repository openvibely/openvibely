package persistence

import (
	"errors"
)

var (
	ErrInsightNotFound = errors.New("insight not found")
)

type InsightFailedTaskPattern struct {
	TaskID    string
	Title     string
	FailCount int
	LastError string
}
