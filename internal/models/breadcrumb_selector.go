package models

import "time"

// BreadcrumbSelector configures a searchable selector for one selected deep resource.
type BreadcrumbSelector struct {
	CreateURL    string
	CreateLabel  string
	ID           string
	Kind         string
	CurrentID    string
	CurrentName  string
	SearchURL    string
	ContextName  string
	ContextValue string
	OriginName   string
	OriginValue  string
	CaretOnly    bool
}

// BreadcrumbSelectorItem is the compact, authoritative result rendered by a selector endpoint.
type BreadcrumbSelectorItem struct {
	ProjectID          string
	ID                 string
	Name               string
	URL                string
	Status             TaskStatus
	Category           TaskCategory
	MergeStatus        MergeStatus
	GoalMet            bool
	HasOpenPullRequest bool
	UpdatedAt          time.Time
}
