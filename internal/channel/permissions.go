package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var ErrInvalidPolicy = errors.New("invalid channel permission change or unverified member")
var ErrReview = errors.New("channel action requires review in Alerts")

// ErrEmailSenderDenied is a definitive policy decision, never a lookup or verification failure.
var ErrEmailSenderDenied = fmt.Errorf("email sender denied: %w", ErrUnavailable)

type Member struct {
	// A GitHub numeric ID is meaningful only within the issuing server. This
	// evidence comes from the adapter, never from a user-supplied endpoint.
	GitHubID    int64  `json:"github_id,omitempty,string"`
	GitHubScope string `json:"github_scope,omitempty"`
	ID          string `json:"id"`
	RunAs       string `json:"run_as,omitempty"`
}

// nil Members inherits. A non-nil empty slice is an explicit denial in list mode.
type Rule struct {
	RunAs   string   `json:"run_as,omitempty"` // Inherited together with Allow all.
	Mode    string   `json:"mode"`
	Members []Member `json:"members"`
}
type Rules map[string]Rule
type Document map[string]Rules // empty key is the provider default

type Field struct {
	Modes []string `json:"modes"`
	List  bool     `json:"list"`
}
type Effective struct {
	Rule
	DestinationNames map[string]string `json:"destination_names,omitempty"`
	InheritsMode     bool              `json:"inherits_mode"`
	InheritsList     bool              `json:"inherits_list"`
	Count            int               `json:"count"`
	UnverifiedIDs    []string          `json:"unverified_ids,omitempty"`
	// A provider lookup cannot restore a sender with an invalid Run as mapping.
	IneligibleSenderIDs []string `json:"-"`
}
type AccountPolicy struct {
	XAccount   string               `json:"x_account,omitempty"` // Numeric OAuth subject for managed X connections.
	Scope      string               `json:"-"`                   // Server-owned identity namespace of the connection.
	ID         string               `json:"id"`
	Name       string               `json:"name"`
	Enabled    bool                 `json:"enabled"`
	Revision   int64                `json:"revision"`
	Assignment int64                `json:"assignment"`
	Values     map[string]Effective `json:"values"`
	Custom     bool                 `json:"custom"`
}
type FilterCounts struct {
	Modes      map[string]int `json:"modes"`
	CustomMode int            `json:"custom_mode"`
	CustomList int            `json:"custom_list"`
}
type Snapshot struct {
	ReadOnlyRunAs   map[string]string       `json:"read_only_run_as,omitempty"`
	OwnSendersOnly  bool                    `json:"own_senders_only,omitempty"`
	DirectMembers   bool                    `json:"direct_members,omitempty"`
	RequireRunAs    bool                    `json:"require_run_as,omitempty"`
	CanEditDefaults bool                    `json:"can_edit_defaults"`
	Operations      []Capability            `json:"operations"`
	Filters         map[string]FilterCounts `json:"filters"`
	Total           int                     `json:"total"`
	ChangedAccounts int                     `json:"changed_accounts"`
	ChangedProvider bool                    `json:"changed_provider"`
	Provider        string                  `json:"provider"`
	Version         string                  `json:"version"`
	Revision        int64                   `json:"revision"`
	Fields          map[string]Field        `json:"fields"`
	Defaults        map[string]Effective    `json:"defaults"`
	Accounts        []AccountPolicy         `json:"accounts"`
	Custom          int                     `json:"custom"`
	Changed         []string                `json:"changed_ids"`
}
type Edit struct {
	Rebind     bool     `json:"rebind,omitempty"` // Reapply a previously checked identity without another provider lookup.
	RefreshIDs []string `json:"refresh_ids,omitempty"`
	RunAs      string   `json:"run_as,omitempty"`
	IDs        []string `json:"ids"`
	Field      string   `json:"field"`
	Op         string   `json:"op"`
	Mode       string   `json:"mode,omitempty"`
	Members    []Member `json:"members"`
	Confirm    bool     `json:"confirm,omitempty"`
}
type Changes struct {
	Draft    string `json:"draft,omitempty"` // Identifies a permission editor, never proof of verification.
	Provider string `json:"provider"`
	Version  string `json:"version"`
	Edits    []Edit `json:"edits"`
}

// Index includes dormant overrides. Never infer customization from membership.
func (s *Snapshot) Index() {
	s.Operations = Capabilities(s.Provider)
	s.Total = len(s.Accounts)
	s.ChangedProvider = slices.Contains(s.Changed, "")
	s.ChangedAccounts = len(s.Changed)
	if s.ChangedProvider {
		s.ChangedAccounts--
	}
	s.Filters = map[string]FilterCounts{}
	for key, f := range s.Fields {
		counts := FilterCounts{Modes: map[string]int{}}
		for _, a := range s.Accounts {
			v := a.Values[key]
			counts.Modes[v.Mode]++
			if !v.InheritsMode {
				counts.CustomMode++
			}
			if f.List && !v.InheritsList {
				counts.CustomList++
			}
		}
		s.Filters[key] = counts
	}
}

func Fields(provider string) map[string]Field {
	f := map[string]Field{}
	for _, c := range Capabilities(provider) {
		if c.Operation == "ingest" {
			if provider == "webhook" {
				f["inbound.endpoint"] = Field{Modes: []string{"off", "enabled"}}
				continue
			}
			if provider == "email" {
				f["inbound.sender"] = Field{[]string{"off", "list", "all"}, true}
				continue
			}
			for _, k := range append(slices.Clone(c.Targets), "sender") {
				f["inbound."+k] = Field{[]string{"off", "list", "all"}, true}
			}
			continue
		}
		modes := []string{"off", "ask", "allow"}
		if provider == "x" && slices.Contains([]string{"timeline", "search", "bookmarks"}, c.Operation) || c.Operation == "read" || c.Operation == "ack" || c.Operation == "publish_branch" || c.Operation == "publish_pr" || c.Operation == "replace_branch" || c.Operation == "forward_feedback" {
			modes = []string{"off", "allow"}
		}
		f["actions."+c.Operation] = Field{Modes: modes}
		for _, k := range c.Targets {
			if k == "user" {
				f["actions.dm"] = Field{Modes: []string{"off", "ask", "allow"}}
			}
			f["outbound."+k] = Field{[]string{"list", "all"}, true}
		}
	}
	if provider == "github" {
		f["inbound.sender"] = Field{[]string{"off", "list", "all"}, true}
	}
	if provider == "telegram" {
		f["inbound.user"] = Field{[]string{"off", "list", "all"}, true}
	}
	return f
}
func (d Document) Resolve(id, key string, f Field) Effective {
	base, own := d[""][key], d[id][key]
	v := Effective{Rule: own, InheritsMode: id != "" && own.Mode == "", InheritsList: id != "" && f.List && own.Members == nil}
	if v.Mode == "" {
		v.Mode, v.RunAs = base.Mode, base.RunAs
	}
	if v.Mode == "" {
		v.Mode = f.Modes[0]
	}
	if f.List && v.Members == nil {
		v.Members = base.Members
		if v.Members == nil {
			v.Members = []Member{}
		}
	}
	v.Count = len(v.Members)
	return v
}
func (d Document) Apply(id string, e Edit, f Field) error {
	if len(f.Modes) == 0 {
		return ErrInvalidPolicy
	}
	r := d[id][e.Field]
	if (e.Op != "mode" && e.Mode != "") || (e.Op != "add" && e.Op != "remove" && e.Op != "replace" && e.Members != nil) {
		return ErrInvalidPolicy
	}
	switch e.Op {
	case "mode":
		if !slices.Contains(f.Modes, e.Mode) {
			return ErrInvalidPolicy
		}
		r.Mode, r.RunAs = e.Mode, e.RunAs
	case "defaults":
		if id == "" {
			return ErrInvalidPolicy
		}
		r = Rule{}
	case "reset_list":
		if id == "" || !f.List {
			return ErrInvalidPolicy
		}
		r.Members = nil
	case "replace", "remove", "add":
		if !f.List || e.Members == nil {
			return ErrInvalidPolicy
		}
		current := d.Resolve(id, e.Field, f).Members
		if e.Op == "replace" && len(e.IDs) > 1 && len(current) > 0 && !e.Confirm {
			return ErrInvalidPolicy
		}
		members := slices.Clone(current)
		if e.Op == "replace" {
			members = []Member{}
		}
		seen := map[string]bool{}
		for _, m := range e.Members {
			if m.ID == "" || strings.TrimSpace(m.ID) != m.ID || seen[m.ID] {
				return ErrInvalidPolicy
			}
			seen[m.ID] = true
			index := slices.IndexFunc(members, func(old Member) bool { return old.ID == m.ID })
			if e.Op == "remove" {
				if index >= 0 {
					members = slices.Delete(members, index, index+1)
				}
			} else if index < 0 {
				members = append(members, m)
			}
		}
		if e.Op != "replace" && slices.Equal(current, members) {
			return nil
		}
		r.Members = members
	default:
		return ErrInvalidPolicy
	}
	// Providers have no parent. Returning to a built-in value is a no-op.
	if id == "" {
		if r.Mode == f.Modes[0] {
			r.Mode = ""
		}
		if len(r.Members) == 0 {
			r.Members = nil
		}
	}
	if r.Mode == "" && r.Members == nil {
		delete(d[id], e.Field)
		if len(d[id]) == 0 {
			delete(d, id)
		}
	} else {
		if d[id] == nil {
			d[id] = Rules{}
		}
		d[id][e.Field] = r
	}
	return nil
}

// SenderActor resolves only explicit delegations. Never substitute the installation owner.
func (d Document) EmailActor(id, sender string) string { return d.SenderActor(id, sender) }
func (d Document) SenderActor(id, sender string) string {
	v := d.Resolve(id, "inbound.sender", Fields("email")["inbound.sender"])
	switch v.Mode {
	case "all":
		return v.RunAs
	case "list":
		for _, m := range v.Members {
			if m.ID == sender {
				return m.RunAs
			}
		}
	}
	return ""
}

// Evaluate combines every applicable gate. The caller separately verifies the
// installation, grant, actor, and the current binding for each matched member.
func (d Document) Evaluate(a Action, verify func(string, Member) bool) error {
	o := a.Origin
	if !Supports(o.Provider, a.Operation, a.Kind) || a.Target == "" {
		return ErrUnavailable
	}
	// Slack D IDs address existing DMs. Keep the conversation ID for delivery,
	// but apply user permissions even when a saved target says "channel".
	policyKind := func(kind, target string) string {
		if o.Provider == "slack" && strings.HasPrefix(target, "D") {
			return "user"
		}
		return kind
	}
	fields := Fields(o.Provider)
	ask := false
	admissionErr := ErrUnavailable
	gate := func(key, target string) bool {
		f, ok := fields[key]
		if !ok {
			return false
		}
		v := d.Resolve(o.ConnectionID, key, f)
		switch v.Mode {
		case "all", "allow", "enabled":
			return true
		case "ask":
			ask = true
			return true
		case "list":
			for _, m := range v.Members {
				if m.ID == target {
					return (m.RunAs == "" || m.RunAs == o.Principal) && verify(key, m)
				}
			}
		}
		// A matching list entry whose verification failed above must remain retryable.
		if o.Provider == "email" && a.Operation == "ingest" && key == "inbound.sender" && (v.Mode == "off" || v.Mode == "list") {
			admissionErr = ErrEmailSenderDenied
		}
		return false
	}
	if (a.Operation == "reply" || a.Operation == "ack") && (o.Sender == "" || a.Kind != o.TargetKind || a.Target != o.Conversation || a.Thread != o.Parent) {
		return ErrUnavailable
	}
	// An explicit reply uses the task as an address. The store verifies the
	// immutable route. The current sender needs outbound access, independent
	// of the original inbound sender's Run as assignment.
	if a.Operation == "ingest" || o.Sender != "" && !a.IsOriginalReply() {
		kind, target := o.TargetKind, o.AdmissionTarget
		if target == "" {
			target = o.Conversation
		}
		if a.Operation == "ingest" {
			kind, target = a.Kind, a.Target
		}
		kind = policyKind(policyKind(kind, o.Conversation), target)
		if o.Provider == "telegram" && kind == "chat" && !strings.HasPrefix(target, "-") {
			kind = "user"
		}
		if o.Sender == "" || o.Provider != "email" && !gate("inbound."+kind, target) || o.Provider != "webhook" && !gate("inbound.sender", o.Sender) {
			return admissionErr
		}
	}
	if a.Operation != "ingest" {
		destination := a.Target
		if a.discordThreadReply() {
			destination = o.AdmissionTarget
		}
		if o.Provider == "telegram" && a.Thread != "" {
			destination += ":" + a.Thread
		}
		// Check the same immutable issue payload on initial dispatch and approval.
		if o.Provider == "github" && a.Operation == "create_issue" {
			var issue struct{ Labels []string }
			if json.Unmarshal([]byte(a.Body), &issue) != nil || len(issue.Labels) > 0 && !gate("actions.labels", "") {
				return ErrUnavailable
			}
		}
		if a.Operation == "forward_feedback" && !gate("actions.read", "") {
			return ErrUnavailable
		}
		kind := policyKind(a.Kind, destination)
		if kind == "user" && (o.Provider == "slack" || o.Provider == "discord") && (a.Operation == "reply" || a.Operation == "ack") {
			destination = o.Sender
		}
		if o.Provider == "x" {
			switch a.Operation {
			case "reply":
				kind, destination = "public", o.Sender
				ask = true
			case "thread", "media", "quote":
				if !gate("actions.send", "") {
					return ErrUnavailable
				}
			case "follow", "unfollow", "repost":
				ask = true
			}
			if kind == "user" {
				ask = true
			}
		}
		operation := a.Operation
		if a.IsOriginalReply() {
			operation = "send"
		}
		if !gate("actions."+operation, "") || !gate("outbound."+kind, destination) || kind == "user" && !gate("actions.dm", "") {
			return ErrUnavailable
		}
	}
	if ask {
		return ErrReview
	}
	return nil
}

// BotProof binds a successful adapter lookup to a specific configuration.
// Proofs are internal request context, never decoded from browser changes.
type BotProof struct {
	Connection, Field, ID string
	Revision              int64
}
type proofKey struct{}

func WithBotProofs(ctx context.Context, proofs map[BotProof]bool) context.Context {
	return context.WithValue(ctx, proofKey{}, proofs)
}
func HasBotProof(ctx context.Context, p BotProof) bool {
	v, _ := ctx.Value(proofKey{}).(map[BotProof]bool)
	return v[p]
}

// GitHub sender lookups are scoped to the account revision validated before
// the request. Never trust an ID supplied by the permission editor as proof.
type GitHubLookup struct {
	Connection, Login string
	Revision          int64
}
type githubLookupsKey struct{}

func WithGitHubLookups(ctx context.Context, lookups map[GitHubLookup]int64) context.Context {
	return context.WithValue(ctx, githubLookupsKey{}, lookups)
}
func GitHubLookupID(ctx context.Context, key GitHubLookup) int64 {
	lookups, _ := ctx.Value(githubLookupsKey{}).(map[GitHubLookup]int64)
	return lookups[key]
}
