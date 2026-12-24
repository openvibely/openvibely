package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/testutil/storefixture"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/idna"
)

type fakeXAPI struct {
	mu sync.Mutex
	me XUser

	posted  []string
	postErr error
}

func (f *fakeXAPI) Me(context.Context) (XUser, error) { return f.me, nil }
func (f *fakeXAPI) Post(_ context.Context, text, reply string) (string, error) {
	f.mu.Lock()
	f.posted = append(f.posted, reply+"|"+text)
	f.mu.Unlock()
	return "posted", f.postErr
}

func (f *fakeXAPI) Posts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posted...)
}

func setupXServiceTest(t testing.TB) (context.Context, *XService, persistence.SettingsStore, persistence.XAuthStore, persistence.XUserProjectStore, *models.Project, *models.Project) {
	return setupXServiceTestWithStores(t, teststores.New(t))
}

func setupXServiceTestWithStores(t testing.TB, db *teststores.Env) (context.Context, *XService, persistence.SettingsStore, persistence.XAuthStore, persistence.XUserProjectStore, *models.Project, *models.Project) {
	ctx := context.Background()
	projects := db.Projects
	p1 := &models.Project{Name: "One"}
	p2 := &models.Project{Name: "Two"}
	require.NoError(t, projects.Create(ctx, p1))
	require.NoError(t, projects.Create(ctx, p2))
	settings := db.Settings
	require.NoError(t, settings.SetMany(ctx, map[string]string{XSettingAccountID: "bot", XSettingSinceID: ""}))
	auth := db.XAuth
	selections := db.XUserProjects
	svc := NewXService(
		XCredentials{ConsumerKey: "a", ConsumerSecret: "b", AccessToken: "c", AccessTokenSecret: "d"},
		settings,
		projects,
		db.LLMConfigs,
		db.Tasks,
		db.Executions,
		db.Schedules,
		nil,
	)
	svc.SetRepositories(auth, selections, db.XTaskContexts, db.XInboundReceipts, db.ThreadInputs)
	return ctx, svc, settings, auth, selections, p1, p2
}

type xProjectResolutionFixture struct {
	ctx       context.Context
	counter   storefixture.IOCounter
	svc       *XService
	projectID string
}

func newXProjectResolutionFixture(tb testing.TB, projectCount int) xProjectResolutionFixture {
	tb.Helper()
	db := teststores.New(tb, teststores.WithIOCounting())
	counter := db.IO
	ctx := context.Background()
	projectRepo := db.Projects
	existingProjects, err := projectRepo.List(ctx)
	require.NoError(tb, err)
	existingProjectCount := len(existingProjects)
	if existingProjectCount >= projectCount {
		tb.Fatalf("fixture already has %d projects, cannot create exact %d-project fixture", existingProjectCount, projectCount)
	}
	var lastProject *models.Project
	for i := existingProjectCount; i < projectCount; i++ {
		project := &models.Project{Name: fmt.Sprintf("X benchmark project %04d", i)}
		if err := projectRepo.Create(ctx, project); err != nil {
			tb.Fatalf("create benchmark project %d: %v", i, err)
		}
		lastProject = project
	}
	authRepo := db.XAuth
	if err := authRepo.Create(ctx, &models.XAuthorizedUser{ProjectID: lastProject.ID, XUserID: "benchmark-author"}); err != nil {
		tb.Fatalf("authorize benchmark user: %v", err)
	}
	selectionRepo := db.XUserProjects
	svc := NewXService(XCredentials{}, db.Settings, projectRepo, nil, nil, nil, nil, nil)
	svc.SetRepositories(authRepo, selectionRepo, nil, nil, nil)
	return xProjectResolutionFixture{
		ctx:       ctx,
		counter:   counter,
		svc:       svc,
		projectID: lastProject.ID,
	}
}

func TestXProjectForUserUsesBoundedUserKeyedAuthorizationLookup(t *testing.T) {
	fixture := newXProjectResolutionFixture(t, 100)
	counter := fixture.counter

	counter.Reset()
	counter.SetEnabled(true)
	for i := 0; i < 2; i++ {
		projectID, err := fixture.svc.projectForUser(fixture.ctx, "benchmark-author")
		require.NoError(t, err)
		require.Equal(t, fixture.projectID, projectID)
	}
	counter.SetEnabled(false)

	statements := counter.Snapshot()
	require.Equal(t, 4, statements.Requests)
	require.Zero(t, statements.ProjectCatalogReads)
}

func TestXProjectForUserPreservesExplicitSelectionAndOrderedFallback(t *testing.T) {
	db := teststores.New(t)
	ctx := context.Background()
	projects := db.Projects
	defaultProject := &models.Project{Name: "Zulu"}
	nameOrderedProject := &models.Project{Name: "Alpha"}
	otherProject := &models.Project{Name: "Bravo"}
	for _, project := range []*models.Project{defaultProject, nameOrderedProject, otherProject} {
		require.NoError(t, projects.Create(ctx, project))
	}
	require.NoError(t, db.Fixtures.SetProjectDefault(ctx, defaultProject.ID, true))

	auth := db.XAuth
	selections := db.XUserProjects
	svc := NewXService(XCredentials{}, db.Settings, projects, nil, nil, nil, nil, nil)
	svc.SetRepositories(auth, selections, nil, nil, nil)

	nameOrderedAuth := &models.XAuthorizedUser{ProjectID: nameOrderedProject.ID, XUserID: "author"}
	otherAuth := &models.XAuthorizedUser{ProjectID: otherProject.ID, XUserID: "author"}
	for _, user := range []*models.XAuthorizedUser{nameOrderedAuth, otherAuth} {
		require.NoError(t, auth.Create(ctx, user))
	}
	projectID, err := svc.projectForUser(ctx, "author")
	require.NoError(t, err)
	require.Equal(t, nameOrderedProject.ID, projectID)

	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: defaultProject.ID, XUserID: "author"}))
	projectID, err = svc.projectForUser(ctx, "author")
	require.NoError(t, err)
	require.Equal(t, defaultProject.ID, projectID)

	require.NoError(t, selections.SetUserProject(ctx, "author", otherProject.ID))
	projectID, err = svc.projectForUser(ctx, "author")
	require.NoError(t, err)
	require.Equal(t, otherProject.ID, projectID)

	require.NoError(t, auth.Delete(ctx, otherProject.ID, otherAuth.ID))
	projectID, err = svc.projectForUser(ctx, "author")
	require.NoError(t, err)
	require.Equal(t, defaultProject.ID, projectID)

	projectID, err = svc.projectForUser(ctx, "unauthorized")
	require.NoError(t, err)
	require.Empty(t, projectID)
}

func BenchmarkXProjectForUserResolution(b *testing.B) {
	for _, projectCount := range []int{100, 1000} {
		b.Run(fmt.Sprintf("%d_projects", projectCount), func(b *testing.B) {
			fixture := newXProjectResolutionFixture(b, projectCount)
			benchmarkXProjectResolution(b, fixture.counter, fixture.projectID, func() (string, error) {
				return fixture.svc.projectForUser(fixture.ctx, "benchmark-author")
			})
		})
	}
}

func benchmarkXProjectResolution(b *testing.B, counter storefixture.IOCounter, want string, resolve func() (string, error)) {
	b.Helper()
	counter.Reset()
	counter.SetEnabled(true)
	got, err := resolve()
	counter.SetEnabled(false)
	if err != nil {
		b.Fatalf("warm resolution: %v", err)
	}
	if got != want {
		b.Fatalf("warm resolution project = %q, want %q", got, want)
	}
	statementCount := counter.Snapshot().Requests

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := resolve()
		if err != nil {
			b.Fatalf("resolve project: %v", err)
		}
		if got != want {
			b.Fatalf("resolved project = %q, want %q", got, want)
		}
	}
	b.ReportMetric(float64(statementCount), "sql_statements/op")
}
func TestXRuntimeProjectSwitchRequiresTargetAuthorizationAndPersists(t *testing.T) {
	ctx, svc, _, auth, selections, p1, p2 := setupXServiceTest(t)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: p1.ID, XUserID: "123"}))
	runtime := svc.runtimeTools("caller-task", p1.ID, "bot", "123", "conv", "tweet", "alice")

	output, handled, isError, err := runtime.Executor(ctx, "switch_project", []byte(`{"project":"Two"}`))
	require.True(t, handled)
	require.True(t, isError)
	require.Error(t, err)
	require.Contains(t, output+err.Error(), "authorized")
	selected, err := selections.GetUserProject(ctx, "123")
	require.NoError(t, err)
	require.Empty(t, selected)

	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: p2.ID, XUserID: "123"}))
	output, handled, isError, err = runtime.Executor(ctx, "switch_project", []byte(`{"project":"Two"}`))
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "Two")
	selected, err = selections.GetUserProject(ctx, "123")
	require.NoError(t, err)
	require.Equal(t, p2.ID, selected)
}

func TestXReplySettingReadFailureDoesNotPost(t *testing.T) {
	db := teststores.New(t)
	settings := db.Settings
	svc := NewXService(
		XCredentials{ConsumerKey: "a", ConsumerSecret: "b", AccessToken: "c", AccessTokenSecret: "d"},
		settings, nil, nil, nil, nil, nil, nil,
	)
	api := &fakeXAPI{}
	svc.SetAPI(api)
	require.NoError(t, db.Close())

	svc.SendReply(context.Background(), "tweet", "must not post", "")
	require.Empty(t, api.posted)
}

func TestXAuthorizedMentionTextPreservesHandlesAndPunctuation(t *testing.T) {
	tests := []struct {
		name     string
		username string
		text     string
		want     string
	}{
		{name: "exact case", username: "openvibely", text: "@openvibely ship it", want: "ship it"},
		{name: "mixed case", username: "openvibely", text: "@OpenVibely ship it", want: "ship it"},
		{name: "prefixed handle", username: "openvibely", text: "@openvibely please check @openvibelybot", want: "please check @openvibelybot"},
		{name: "repeated mentions", username: "openvibely", text: "@OpenVibely, please ask @OPENVIBELY!", want: ", please ask !"},
		{name: "punctuation adjacent", username: "openvibely", text: "Please check (@OpenVibely), now.", want: "Please check (), now."},
		{name: "ordinary at sign", username: "openvibely", text: "Keep email@example.com and @someone unchanged", want: "Keep email@example.com and @someone unchanged"},
		{name: "empty username", username: "", text: "Keep email@example.com and @someone and @openvibely unchanged", want: "Keep email@example.com and @someone and @openvibely unchanged"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, strings.TrimSpace(stripXSelfMentions(tt.text, tt.username)))
		})
	}
}
func TestXReplyRequiresOriginatingAccount(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)
	svc.me = XUser{ID: "new-account", Username: "new"}

	require.False(t, svc.SendReplyForAccount(ctx, "old-account", "tweet", "response", ""))
	require.Empty(t, api.posted)
	require.True(t, svc.SendReplyForAccount(ctx, "new-account", "tweet", "response", ""))
	require.Equal(t, []string{"tweet|response"}, api.posted)
}

func TestXRuntimeOwnsOnlyIdentitySensitiveOverrides(t *testing.T) {
	ctx, svc, _, auth, _, project, _ := setupXServiceTest(t)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: project.ID, XUserID: "123"}))
	runtime := svc.RuntimeTools("caller", project.ID, "bot", "123", "conversation", "tweet", "alice")
	names := map[string]bool{}
	for _, def := range runtime.Definitions {
		names[def.Name] = true
	}
	require.True(t, names["switch_project"])
	require.True(t, names["create_task"])
	require.True(t, names["send_to_task"])
	require.False(t, names["list_channels"], "generic handler must retain complete cross-channel status dependencies")
	require.False(t, names["view_pulse"], "generic handler must retain complete upcoming-work dependencies")
}

func TestXImmediateTaskThreadRunCarriesAuthorizedRuntimeTools(t *testing.T) {
	ctx, svc, _, auth, selections, project, targetProject := setupXServiceTest(t)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: project.ID, XUserID: "123"}))
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: targetProject.ID, XUserID: "123"}))
	agent := &models.LLMConfig{Name: "X Task Agent", Provider: models.ProviderTest, Model: "test", IsDefault: true}
	require.NoError(t, svc.llmConfigRepo.Create(ctx, agent))
	task := &models.Task{ProjectID: project.ID, Title: "X follow-up target", Prompt: "initial", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, AgentID: &agent.ID}
	require.NoError(t, svc.taskRepo.Create(ctx, task))
	var run ChannelTaskRunRequest
	svc.SetRuntime(nil, nil, nil, nil, func(_ context.Context, req ChannelTaskRunRequest) { run = req }, nil, nil, nil)

	runtime := svc.RuntimeTools("caller", project.ID, "bot", "123", "conversation", "tweet", "alice")
	payload, err := json.Marshal(SendToTaskRequest{TaskID: task.ID, Message: "continue"})
	require.NoError(t, err)
	output, handled, isError, err := runtime.Executor(ctx, "send_to_task", payload)
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "started processing")
	require.NotNil(t, run.RuntimeTools)

	output, handled, isError, err = run.RuntimeTools.Executor(ctx, "switch_project", json.RawMessage(`{"project":"Two"}`))
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "Two")
	selected, err := selections.GetUserProject(ctx, "123")
	require.NoError(t, err)
	require.Equal(t, targetProject.ID, selected)
}

func TestXTweetIDsSortNumerically(t *testing.T) {
	require.True(t, xTweetIDLess("9", "10"))
	require.True(t, xTweetIDLess("0009", "10"))
	require.False(t, xTweetIDLess("10", "9"))
}

func TestXDisconnectedAndResponsesDisabledFailClosed(t *testing.T) {
	_, incomplete, _, _, _, _, _ := setupXServiceTest(t)
	incomplete.credentials = XCredentials{}
	require.Error(t, incomplete.Start())
	require.False(t, incomplete.Status().Running)

	ctx, svc, settings, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)
	require.NoError(t, settings.Set(ctx, XSettingSendResponses, "false"))
	svc.SendReply(ctx, "tweet", "response", "")
	require.Empty(t, api.posted)
}

func TestXOutboundUsesWeightedPostLimit(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	maxURL := "https://example.com/" + strings.Repeat("a", xMaxURLLength-len("https://example.com/"))
	overlongURL := maxURL + "a"
	tcoAtLimit := strings.Repeat("x", 240) + " https://t.co/" + strings.Repeat("a", xMaxTCOURLSlugLength)
	tcoOverLimit := strings.Repeat("x", 240) + " https://t.co/" + strings.Repeat("a", xMaxTCOURLSlugLength+1)
	overlongIDNALabel := strings.Repeat("x", 120) + " " + strings.Repeat("界", 80) + ".com"
	multiSuffixURL := strings.Repeat("x", 241) + " example.com.例.foo.org"
	idnaDomainWithExpandedLimit := strings.Repeat("界.", 500) + "com"
	unicodeURLOverEncodedLimit := "https://" + idnaDomainWithExpandedLimit
	unicodeURLOverEncodedLimit += "/" + strings.Repeat("a", xMaxURLLength-xUTF16Length(unicodeURLOverEncodedLimit)-1)
	encodedIDNADomain, err := idna.Punycode.ToASCII(idnaDomainWithExpandedLimit)
	require.NoError(t, err)
	require.LessOrEqual(t, xUTF16Length(unicodeURLOverEncodedLimit), xMaxURLLength)
	require.Greater(t, xUTF16Length(unicodeURLOverEncodedLimit)+xUTF16Length(encodedIDNADomain)-xUTF16Length(idnaDomainWithExpandedLimit), xMaxURLLength)
	overlongUnicodePrefixURL := strings.Repeat("界.", 2040) + "example.com"
	require.Greater(t, xUTF16Length(overlongUnicodePrefixURL)+xUTF16Length("https://"), xMaxURLLength)

	tests := []struct {
		name       string
		text       string
		shouldPost bool
	}{
		{name: "ascii at limit", text: strings.Repeat("x", 280), shouldPost: true},
		{name: "emoji at weighted limit", text: strings.Repeat("😀", 140), shouldPost: true},
		{name: "family emoji entities at weighted limit", text: strings.Repeat("👨‍⚕️", 140), shouldPost: true},
		{name: "flag emoji entities at weighted limit", text: strings.Repeat("🇺🇸", 140), shouldPost: true},
		{name: "keycap emoji entities at weighted limit", text: strings.Repeat("1️⃣", 140), shouldPost: true},
		{name: "emoji over limit", text: strings.Repeat("😀", 141), shouldPost: false},
		{name: "CJK over limit", text: strings.Repeat("界", 141), shouldPost: false},
		{name: "URL over limit despite rune count", text: strings.Repeat("x", 258) + " https://example.com", shouldPost: false},
		{name: "URL followed by CJK path text", text: strings.Repeat("x", 255) + " https://example.com/界", shouldPost: false},
		{name: "URL followed immediately by CJK text", text: strings.Repeat("x", 255) + " https://example.com界", shouldPost: false},
		{name: "URL query is a fixed-length entity", text: strings.Repeat("x", 257) + " https://x.co?x=y", shouldPost: false},
		{name: "URL fragment is ordinary text", text: strings.Repeat("x", 256) + " https://x.co#fragment", shouldPost: false},
		{name: "trailing URL punctuation is ordinary text", text: strings.Repeat("x", 256) + " https://x.co.", shouldPost: false},
		{name: "malformed URL-shaped text remains ordinary text", text: strings.Repeat("x", 258) + " https://not-a-url", shouldPost: true},
		{name: "pseudo-TLD is not a URL entity", text: strings.Repeat("x", 258) + " example.invalid", shouldPost: true},
		{name: "embedded email is not a URL entity", text: strings.Repeat("x", 258) + " hello@example.com", shouldPost: true},
		{name: "URL exactly at provider maximum", text: maxURL, shouldPost: true},
		{name: "URL over provider maximum", text: overlongURL, shouldPost: false},
		{name: "t.co slug at provider maximum", text: tcoAtLimit, shouldPost: true},
		{name: "t.co slug over provider maximum", text: tcoOverLimit, shouldPost: false},
		{name: "IDNA label over provider maximum", text: overlongIDNALabel, shouldPost: false},
		{name: "multiple URL entities separated by Unicode label", text: multiSuffixURL, shouldPost: false},
		{name: "Unicode URL exceeds provider maximum after Punycode expansion", text: unicodeURLOverEncodedLimit, shouldPost: false},
		{name: "overlong full protocol-less Unicode-prefixed URL", text: overlongUnicodePrefixURL, shouldPost: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api.posted = nil
			result := svc.SendOutboundMessage(ctx, "me", "", tt.text)
			if tt.shouldPost {
				require.True(t, result.OK)
				require.Len(t, api.posted, 1)
			} else {
				require.False(t, result.OK)
				require.Empty(t, api.posted)
			}
		})
	}
}

func TestXIDNAPunycodeExpansionRejectsURLEntityAndTruncatesReply(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	domain := strings.Repeat("界.", 500) + "com"
	url := "https://" + domain
	url += "/" + strings.Repeat("a", xMaxURLLength-xUTF16Length(url)-1)
	encodedDomain, err := idna.Punycode.ToASCII(domain)
	require.NoError(t, err)
	require.Equal(t, xMaxURLLength, xUTF16Length(url))
	require.Greater(t, xUTF16Length(url)+xUTF16Length(encodedDomain)-xUTF16Length(domain), xMaxURLLength)

	require.Empty(t, xURLRanges(url))
	result := svc.SendOutboundMessage(ctx, "me", "", url)
	require.False(t, result.OK)
	require.Empty(t, api.posted)

	svc.SendReply(ctx, "tweet", url, "")
	require.Len(t, api.posted, 1)
	posted := strings.TrimPrefix(api.posted[0], "tweet|")
	require.NotEqual(t, url, posted)
	require.Contains(t, posted, "…")
	require.LessOrEqual(t, xWeightedPostLength(posted), xMaxWeightedPostLength)
}

func TestXReplyTruncatesToWeightedPostLimit(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	svc.SendReply(ctx, "tweet", strings.Repeat("😀", 141), "")
	require.Equal(t, []string{"tweet|" + strings.Repeat("😀", 139) + "…"}, api.posted)

	api.posted = nil
	svc.SendReply(ctx, "tweet", strings.Repeat("x", 281), "")
	require.Equal(t, []string{"tweet|" + strings.Repeat("x", 278) + "…"}, api.posted)
}

func TestXWeightedLengthConformanceRegressions(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	directCases := []struct {
		name       string
		text       string
		shouldPost bool
	}{
		{name: "text presentation variation selector", text: strings.Repeat("✈︎", 94), shouldPost: false},
		{name: "unsupported arbitrary ZWJ sequence", text: strings.Repeat("😀\u200d😀", 57), shouldPost: false},
		{name: "NFC equivalent decomposed text", text: strings.Repeat("e\u0301", 141), shouldPost: true},
		{name: "valid bare IDN URL", text: strings.Repeat("x", 258) + " example.рф", shouldPost: false},
		{name: "valid bare URL after Unicode prefix", text: strings.Repeat("x", 258) + " 例.example.com", shouldPost: false},
		{name: "valid bare URL inside mixed Unicode label", text: strings.Repeat("x", 258) + " 例example.com", shouldPost: false},
		{name: "valid bare Unicode TLD URL inside mixed Unicode label", text: strings.Repeat("x", 258) + " 例example.рф", shouldPost: false},
		{name: "valid URL with inner ACE-prefixed label", text: strings.Repeat("x", 257) + " https://foo.xn--é.com", shouldPost: false},
		{name: "bare URL port is ordinary suffix", text: strings.Repeat("x", 251) + " example.com:12345", shouldPost: false},
		{name: "bare URL query is ordinary suffix", text: strings.Repeat("x", 249) + " example.com?foo=bar", shouldPost: false},
		{name: "mixed ACE-prefixed Unicode domain remains ordinary text", text: strings.Repeat("x", 257) + " https://xn--abc.界.com", shouldPost: true},
	}
	for _, tt := range directCases {
		t.Run(tt.name, func(t *testing.T) {
			api.posted = nil
			result := svc.SendOutboundMessage(ctx, "me", "", tt.text)
			if tt.shouldPost {
				require.True(t, result.OK)
				require.Equal(t, []string{"|" + tt.text}, api.posted)
				return
			}
			require.False(t, result.OK)
			require.Empty(t, api.posted)
		})
	}
}

func TestXEmojiRangesRespectVariationSelectorPresentation(t *testing.T) {
	require.Len(t, xEmojiRanges("✈"), 1)
	require.Empty(t, xEmojiRanges("✈︎"))
	ranges := xEmojiRanges("✈️")
	require.Len(t, ranges, 1)
	require.Equal(t, "✈️", "✈️"[ranges[0].start:ranges[0].end])
}

func TestXIDNASeparatorsRespectOuterASCIIDotLabelLimits(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	for _, tt := range []struct {
		name      string
		separator string
	}{
		{name: "ideographic full stop", separator: "\u3002"},
		{name: "fullwidth full stop", separator: "\uff0e"},
		{name: "halfwidth ideographic full stop", separator: "\uff61"},
	} {
		t.Run(tt.name+" valid within outer label", func(t *testing.T) {
			domain := "example" + tt.separator + "foo.com"
			url := "https://" + domain
			require.True(t, xURLIDNADomainValid(domain))
			ranges := xURLRanges(url)
			require.Len(t, ranges, 1)
			require.Equal(t, url, url[ranges[0].start:ranges[0].end])

			text := strings.Repeat("x", 256) + " " + url
			api.posted = nil
			result := svc.SendOutboundMessage(ctx, "me", "", text)
			require.True(t, result.OK)
			require.Equal(t, []string{"|" + text}, api.posted)
		})

		t.Run(tt.name+" preserves inner ACE-looking label", func(t *testing.T) {
			domain := "foo" + tt.separator + "xn--a.com"
			url := "https://" + domain
			require.True(t, xURLIDNADomainValid(domain))
			ranges := xURLRanges(url)
			require.Len(t, ranges, 1)
			require.Equal(t, url, url[ranges[0].start:ranges[0].end])

			text := strings.Repeat("x", 256) + " " + url
			api.posted = nil
			result := svc.SendOutboundMessage(ctx, "me", "", text)
			require.True(t, result.OK)
			require.Equal(t, []string{"|" + text}, api.posted)
		})

		t.Run(tt.name+" overlong outer label", func(t *testing.T) {
			domain := strings.Repeat("a"+tt.separator, 32) + "example.com"
			url := "https://" + domain
			require.False(t, xURLIDNADomainValid(domain))
			require.Empty(t, xURLRanges(url))

			text := strings.Repeat("x", 256) + " " + url
			api.posted = nil
			result := svc.SendOutboundMessage(ctx, "me", "", text)
			require.False(t, result.OK)
			require.Empty(t, api.posted)

			api.posted = nil
			svc.SendReply(ctx, "tweet", text, "")
			require.Len(t, api.posted, 1)
			posted := strings.TrimPrefix(api.posted[0], "tweet|")
			require.NotEqual(t, text, posted)
			require.Contains(t, posted, "…")
			require.LessOrEqual(t, xWeightedPostLength(posted), xMaxWeightedPostLength)
		})
	}
}

func TestXIDNASeparatorsPreserveEmptyInnerSegments(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	for _, tt := range []struct {
		name      string
		separator string
	}{
		{name: "ideographic full stop", separator: "\u3002"},
		{name: "fullwidth full stop", separator: "\uff0e"},
		{name: "halfwidth ideographic full stop", separator: "\uff61"},
	} {
		for _, variant := range []struct {
			name   string
			domain string
		}{
			{name: "leading", domain: tt.separator + "foo.com"},
			{name: "consecutive", domain: "foo" + tt.separator + tt.separator + "bar.com"},
			{name: "trailing", domain: "foo" + tt.separator + ".com"},
		} {
			t.Run(tt.name+" "+variant.name, func(t *testing.T) {
				url := "https://" + variant.domain
				require.True(t, xURLIDNADomainValid(variant.domain))
				ranges := xURLRanges(url)
				require.Len(t, ranges, 1)
				require.Equal(t, url, url[ranges[0].start:ranges[0].end])

				text := strings.Repeat("x", 254) + " " + url + "!!!"
				api.posted = nil
				result := svc.SendOutboundMessage(ctx, "me", "", text)
				require.False(t, result.OK)
				require.Empty(t, api.posted)

				api.posted = nil
				svc.SendReply(ctx, "tweet", text, "")
				require.Equal(t, []string{"tweet|" + strings.Repeat("x", 254) + " " + url + "…"}, api.posted)
				require.Equal(t, xMaxWeightedPostLength, xWeightedPostLength(strings.Repeat("x", 254)+" "+url+"…"))
			})
		}
	}
}

func TestXURLRangesFollowTwitterTextEntityBoundaries(t *testing.T) {
	maxURL := "https://example.com/" + strings.Repeat("a", xMaxURLLength-len("https://example.com/"))
	overlongURL := maxURL + "a"
	tcoAtLimit := "https://t.co/" + strings.Repeat("a", xMaxTCOURLSlugLength)
	tcoOverLimit := "https://t.co/" + strings.Repeat("a", xMaxTCOURLSlugLength+1)
	tcoWithExtraPath := tcoAtLimit + "/extra"
	overlongUnicodePrefixURL := strings.Repeat("界.", 2040) + "example.com"
	overlongInnerACEURL := "https://foo.xn--" + strings.Repeat("é", 100) + ".com"
	tests := []struct {
		name     string
		text     string
		expected []string
	}{
		{name: "internationalized domain", text: "example.рф", expected: []string{"example.рф"}},
		{name: "internationalized subdomain is not protocolless URL", text: "пример.рф", expected: []string{}},
		{name: "Unicode prefix before ASCII protocolless URL", text: "例.example.com", expected: []string{"example.com"}},
		{name: "ASCII URL inside mixed Unicode label", text: "例example.com", expected: []string{"example.com"}},
		{name: "Unicode TLD URL inside mixed Unicode label", text: "例example.рф", expected: []string{"example.рф"}},
		{name: "multiple ASCII URLs separated by Unicode label", text: "example.com.例.foo.org", expected: []string{"example.com", "foo.org"}},
		{name: "inner ACE-prefixed Unicode label", text: "https://foo.xn--é.com", expected: []string{"https://foo.xn--é.com"}},
		{name: "overlong inner ACE-prefixed Unicode label", text: overlongInnerACEURL, expected: []string{}},
		{name: "bare URL port is ordinary suffix", text: "example.com:12345", expected: []string{"example.com"}},
		{name: "bare URL port with path remains attached", text: "example.com:12345/path?foo=bar", expected: []string{"example.com:12345/path?foo=bar"}},
		{name: "bare URL query is ordinary suffix", text: "example.com?foo=bar", expected: []string{"example.com"}},
		{name: "bare URL query slash is ordinary suffix", text: "example.com?foo=/bar", expected: []string{"example.com"}},
		{name: "bare URL slash path and query remain attached", text: "example.com/path?foo=bar", expected: []string{"example.com/path?foo=bar"}},
		{name: "uppercase path and query", text: "HTTPS://EXAMPLE.COM/Path?X=Y", expected: []string{"HTTPS://EXAMPLE.COM/Path?X=Y"}},
		{name: "balanced path punctuation", text: "https://example.com/(foo).", expected: []string{"https://example.com/(foo)"}},
		{name: "slash before unsupported Unicode path", text: "https://example.com/界", expected: []string{"https://example.com/"}},
		{name: "fragment after authority", text: "https://example.com#fragment", expected: []string{"https://example.com"}},
		{name: "trailing punctuation", text: "https://example.com/path).", expected: []string{"https://example.com/path"}},
		{name: "email address", text: "hello@example.com", expected: []string{}},
		{name: "pseudo-TLD", text: "example.invalid", expected: []string{}},
		{name: "URL after slash", text: "foo/example.com", expected: []string{}},
		{name: "URL after hyphen", text: "-example.com", expected: []string{}},
		{name: "malformed protocol URL", text: "https://not-a-url", expected: []string{}},
		{name: "mixed ACE-prefixed Unicode domain", text: "https://xn--abc.界.com", expected: []string{}},
		{name: "URL exactly at provider maximum", text: maxURL, expected: []string{maxURL}},
		{name: "URL over provider maximum", text: overlongURL, expected: []string{}},
		{name: "t.co slug exactly at maximum", text: tcoAtLimit, expected: []string{tcoAtLimit}},
		{name: "t.co slug over maximum", text: tcoOverLimit, expected: []string{}},
		{name: "t.co path after slug is ordinary text", text: tcoWithExtraPath, expected: []string{tcoAtLimit}},
		{name: "overlong full protocol-less Unicode-prefixed URL", text: overlongUnicodePrefixURL, expected: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := make([]string, 0, len(tt.expected))
			for _, url := range xURLRanges(tt.text) {
				got = append(got, tt.text[url.start:url.end])
			}
			require.Equal(t, tt.expected, got)
		})
	}
}

func TestXReplyConformanceTruncatesEntitiesWithoutProviderRejection(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)
	multiSuffixURL := strings.Repeat("x", 241) + " example.com.例.foo.org"

	tests := []struct {
		name     string
		text     string
		expected string
	}{
		{name: "text presentation variation selector", text: strings.Repeat("✈︎", 94), expected: strings.Repeat("✈︎", 69) + "…"},
		{name: "unsupported arbitrary ZWJ sequence", text: strings.Repeat("😀\u200d😀", 57), expected: strings.Repeat("😀\u200d😀", 55) + "…"},
		{name: "CJK text", text: strings.Repeat("界", 141), expected: strings.Repeat("界", 139) + "…"}, {name: "URL entity", text: strings.Repeat("x", 258) + " example.рф", expected: strings.Repeat("x", 258) + " …"},
		{name: "URL after Unicode prefix", text: strings.Repeat("x", 258) + " 例.example.com", expected: strings.Repeat("x", 258) + " 例.…"},
		{name: "URL inside mixed Unicode label", text: strings.Repeat("x", 258) + " 例example.com", expected: strings.Repeat("x", 258) + " 例…"},
		{name: "multiple URL entities separated by Unicode label", text: multiSuffixURL, expected: strings.Repeat("x", 241) + " example.com.例.…"},
		{name: "URL followed by CJK text", text: strings.Repeat("x", 255) + " https://example.com/界", expected: strings.Repeat("x", 255) + " …"},
		{name: "decomposed text preserves original prefix boundary", text: strings.Repeat("e\u0301", 281), expected: strings.Repeat("e\u0301", 278) + "…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api.posted = nil
			svc.SendReply(ctx, "tweet", tt.text, "")
			require.Equal(t, []string{"tweet|" + tt.expected}, api.posted)
			require.LessOrEqual(t, xWeightedPostLength(tt.expected), xMaxWeightedPostLength)
		})
	}
}

func TestXReplyRejectsOversizedURLEntitiesBeforeProviderPost(t *testing.T) {
	ctx, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	maxURL := "https://example.com/" + strings.Repeat("a", xMaxURLLength-len("https://example.com/"))
	overlongURL := maxURL + "a"
	tcoOverLimit := "https://t.co/" + strings.Repeat("a", xMaxTCOURLSlugLength+1)
	overlongUnicodePrefixURL := strings.Repeat("界.", 2040) + "example.com"
	for _, text := range []string{
		overlongURL,
		strings.Repeat("x", 240) + " " + tcoOverLimit,
		overlongUnicodePrefixURL,
		strings.Repeat("x", 258) + " 例example.рф",
		strings.Repeat("x", 257) + " https://foo.xn--é.com",
		strings.Repeat("x", 251) + " example.com:12345",
		strings.Repeat("x", 249) + " example.com?foo=bar",
	} {
		api.posted = nil
		svc.SendReply(ctx, "tweet", text, "")
		require.Len(t, api.posted, 1)
		posted := strings.TrimPrefix(api.posted[0], "tweet|")
		require.NotEqual(t, text, posted)
		require.LessOrEqual(t, xWeightedPostLength(posted), xMaxWeightedPostLength)
	}
}

func TestXReplyDisabledOrEmptyDoesNotPost(t *testing.T) {
	ctx, svc, settings, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{}
	svc.SetAPI(api)

	require.NoError(t, settings.Set(ctx, XSettingSendResponses, "false"))
	svc.SendReply(ctx, "tweet", "disabled", "")
	require.Empty(t, api.posted)

	require.NoError(t, settings.Set(ctx, XSettingSendResponses, "true"))
	svc.SendReply(ctx, "tweet", "  \t\n", "")
	require.Empty(t, api.posted)
}

func TestXOutboundRejectsUnsupportedTargetAndOversizeAndPropagatesProviderFailure(t *testing.T) {
	_, svc, _, _, _, _, _ := setupXServiceTest(t)
	api := &fakeXAPI{postErr: errors.New("write access unavailable")}
	svc.SetAPI(api)

	result := svc.SendOutboundMessage(context.Background(), "123", "", "hello")
	require.False(t, result.OK)
	require.Empty(t, api.posted)
	result = svc.SendOutboundMessage(context.Background(), "me", "", strings.Repeat("x", 281))
	require.False(t, result.OK)
	require.Empty(t, api.posted)
	result = svc.SendOutboundMessage(context.Background(), "me", "", "short")
	require.False(t, result.OK)
	require.Contains(t, result.Error, "write access unavailable")
}

func TestXRuntimeCreateSwarmTaskPreservesReplyContext(t *testing.T) {
	ctx, svc, _, _, _, project, _ := setupXServiceTest(t)
	taskSvc := NewTaskService(svc.taskRepo, nil, nil)
	swarmSvc := NewSwarmService(taskSvc, svc.taskRepo, nil, nil)
	taskSvc.SetSwarmService(swarmSvc)
	svc.taskSvc = taskSvc

	runtime := svc.RuntimeTools("parent-task", project.ID, "bot", "author", "conversation", "source-tweet", "alice")
	output, handled, isError, err := runtime.Executor(ctx, "create_swarm_task", json.RawMessage(`{"title":"X swarm","prompt":"preserve the destination","category":"backlog"}`))
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "X swarm")

	tasks, err := svc.taskRepo.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, models.TaskOriginX, tasks[0].CreatedVia)
	meta, err := svc.taskContextRepo.GetByTaskID(ctx, tasks[0].ID)
	require.NoError(t, err)
	require.NotNil(t, meta)
	require.Equal(t, project.ID, meta.ProjectID)
	require.Equal(t, "bot", meta.AccountID)
	require.Equal(t, "conversation", meta.ConversationID)
	require.Equal(t, "source-tweet", meta.ReplyToTweetID)
	require.Equal(t, "author", meta.XUserID)
	require.Equal(t, "alice", meta.Username)
}

func TestXRuntimeCreateTaskPersistsReplyContextBeforeWorkerSubmission(t *testing.T) {
	db := teststores.New(t)
	ctx := context.Background()
	projectRepo := db.Projects
	project := &models.Project{Name: "X runtime project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	settingsRepo := db.Settings
	require.NoError(t, settingsRepo.Set(ctx, XSettingSendResponses, "true"))
	llmConfigRepo := db.LLMConfigs
	agent := &models.LLMConfig{
		Name:           "X auto-start test model",
		Provider:       models.ProviderTest,
		Model:          "test",
		IsDefault:      true,
		AutoStartTasks: true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	taskRepo := db.Tasks
	worker := NewWorkerService(nil, 1, projectRepo)
	worker.SetTaskRepo(taskRepo)
	// Submit notifies observers without blocking; retain the event even if
	// the producer runs before this test starts receiving.
	worker.submitted = make(chan models.Task, 1)
	taskSvc := NewTaskService(taskRepo, db.Attachments, worker)
	xTaskContextRepo := db.XTaskContexts
	xSvc := NewXService(
		XCredentials{ConsumerKey: "a", ConsumerSecret: "b", AccessToken: "c", AccessTokenSecret: "d"},
		settingsRepo,
		projectRepo,
		llmConfigRepo,
		taskRepo,
		db.Executions,
		db.Schedules,
		taskSvc,
	)
	xSvc.SetRepositories(db.XAuth, db.XUserProjects, xTaskContextRepo, db.XInboundReceipts, db.ThreadInputs)
	xSvc.me = XUser{ID: "bot", Username: "openvibely"}
	xSvc.SetAPI(&fakeXAPI{me: xSvc.me})

	runtime := xSvc.RuntimeTools("parent-task", project.ID, "bot", "author", "conversation", "source-tweet", "alice")
	type actionResult struct {
		output  string
		handled bool
		isError bool
		err     error
	}
	resultCh := make(chan actionResult, 1)
	go func() {
		output, handled, isError, err := runtime.Executor(ctx, "create_task", json.RawMessage(`{"title":"Child task","prompt":"complete immediately"}`))
		resultCh <- actionResult{output: output, handled: handled, isError: isError, err: err}
	}()

	var submitted models.Task
	select {
	case submitted = <-worker.Submitted():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime task submission")
	}
	meta, err := xTaskContextRepo.GetByTaskID(ctx, submitted.ID)
	require.NoError(t, err)
	require.NotNil(t, meta, "X reply context must exist before worker submission")
	require.Equal(t, project.ID, meta.ProjectID)
	require.Equal(t, "bot", meta.AccountID)
	require.Equal(t, "conversation", meta.ConversationID)
	require.Equal(t, "source-tweet", meta.ReplyToTweetID)
	require.Equal(t, "author", meta.XUserID)
	require.Equal(t, "alice", meta.Username)
	stored, err := taskRepo.GetByID(ctx, submitted.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, models.TaskOriginX, stored.CreatedVia)

	select {
	case result := <-resultCh:
		require.True(t, result.handled)
		require.False(t, result.isError)
		require.NoError(t, result.err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for create_task result")
	}
}

type xRuntimeWorkerFixture struct {
	ctx              context.Context
	db               *teststores.Env
	project          *models.Project
	taskRepo         persistence.TaskStore
	xTaskContextRepo persistence.XTaskContextStore
	worker           *WorkerService
	xSvc             *XService
	api              *fakeXAPI
	mockLLM          *testutil.MockLLMCaller
}

func newXRuntimeWorkerFixture(t *testing.T) *xRuntimeWorkerFixture {
	t.Helper()
	ctx := context.Background()
	db := teststores.New(t)
	projectRepo := db.Projects
	project := &models.Project{Name: "X runtime worker project"}
	require.NoError(t, projectRepo.Create(ctx, project))

	settingsRepo := db.Settings
	require.NoError(t, settingsRepo.Set(ctx, XSettingSendResponses, "true"))
	llmConfigRepo := db.LLMConfigs
	agent := &models.LLMConfig{
		Name:           "X auto-start worker model",
		Provider:       models.ProviderTest,
		Model:          "test",
		IsDefault:      true,
		AutoStartTasks: true,
	}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))

	taskRepo := db.Tasks
	execRepo := db.Executions
	scheduleRepo := db.Schedules
	attachmentRepo := db.Attachments
	llmSvc := NewLLMService(llmConfigRepo, execRepo, taskRepo, projectRepo, scheduleRepo, attachmentRepo)
	mockLLM := testutil.NewMockLLMCaller()
	mockLLM.Response = "child completed"
	mockLLM.TextOnly = mockLLM.Response
	llmSvc.SetLLMCaller(mockLLM)

	worker := NewWorkerService(llmSvc, 1, projectRepo)
	worker.SetTaskRepo(taskRepo)
	worker.SetLLMConfigRepo(llmConfigRepo)
	worker.SetExecutionRepo(execRepo)
	taskSvc := NewTaskService(taskRepo, attachmentRepo, worker)
	llmSvc.SetTaskService(taskSvc)

	xTaskContextRepo := db.XTaskContexts
	xSvc := NewXService(
		XCredentials{ConsumerKey: "a", ConsumerSecret: "b", AccessToken: "c", AccessTokenSecret: "d"},
		settingsRepo,
		projectRepo,
		llmConfigRepo,
		taskRepo,
		execRepo,
		scheduleRepo,
		taskSvc,
	)
	xSvc.SetRepositories(db.XAuth, db.XUserProjects, xTaskContextRepo, db.XInboundReceipts, db.ThreadInputs)
	xSvc.me = XUser{ID: "bot", Username: "openvibely"}
	api := &fakeXAPI{me: xSvc.me}
	xSvc.SetAPI(api)
	llmSvc.SetXService(xSvc)

	worker.Start(ctx)
	t.Cleanup(worker.Stop)
	return &xRuntimeWorkerFixture{
		ctx:              ctx,
		db:               db,
		project:          project,
		taskRepo:         taskRepo,
		xTaskContextRepo: xTaskContextRepo,
		worker:           worker,
		xSvc:             xSvc,
		api:              api,
		mockLLM:          mockLLM,
	}
}

type xRuntimeTaskAdmissionObservation struct {
	task   models.Task
	stored *models.Task
	meta   *models.XTaskContext
	err    error
}

func TestXRuntimeCreateTaskCompletesWithExactlyOneReply(t *testing.T) {
	fixture := newXRuntimeWorkerFixture(t)
	admissionCh := make(chan xRuntimeTaskAdmissionObservation, 1)
	fixture.worker.beforeOrdinaryTaskClaim = func(task models.Task) {
		observation := xRuntimeTaskAdmissionObservation{task: task}
		observation.stored, observation.err = fixture.taskRepo.GetByID(fixture.ctx, task.ID)
		if observation.err == nil {
			observation.meta, observation.err = fixture.xTaskContextRepo.GetByTaskID(fixture.ctx, task.ID)
		}
		admissionCh <- observation
	}
	runtime := fixture.xSvc.RuntimeTools("parent-task", fixture.project.ID, "bot", "author", "conversation", "source-tweet", "alice")

	output, handled, isError, err := runtime.Executor(fixture.ctx, "create_task", json.RawMessage(`{"title":"Child task","prompt":"complete immediately"}`))
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "[TASK_ID:")

	select {
	case observation := <-admissionCh:
		require.NoError(t, observation.err)
		require.Equal(t, models.TaskOriginX, observation.task.CreatedVia)
		require.NotNil(t, observation.stored)
		require.Equal(t, models.TaskOriginX, observation.stored.CreatedVia)
		require.NotNil(t, observation.meta, "X reply context must exist before worker claim")
		require.Equal(t, fixture.project.ID, observation.meta.ProjectID)
		require.Equal(t, "bot", observation.meta.AccountID)
		require.Equal(t, "conversation", observation.meta.ConversationID)
		require.Equal(t, "source-tweet", observation.meta.ReplyToTweetID)
		require.Equal(t, "author", observation.meta.XUserID)
		require.Equal(t, "alice", observation.meta.Username)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker claim admission")
	}

	var completed *models.Task
	require.Eventually(t, func() bool {
		tasks, listErr := fixture.taskRepo.ListByProject(fixture.ctx, fixture.project.ID, "")
		if listErr != nil || len(tasks) != 1 {
			return false
		}
		if tasks[0].Status != models.StatusCompleted {
			return false
		}
		completed = &tasks[0]
		return true
	}, 2*time.Second, 10*time.Millisecond)
	require.NotNil(t, completed)
	require.Equal(t, models.TaskOriginX, completed.CreatedVia)

	meta, err := fixture.xTaskContextRepo.GetByTaskID(fixture.ctx, completed.ID)
	require.NoError(t, err)
	require.Equal(t, &models.XTaskContext{
		TaskID:         completed.ID,
		ProjectID:      fixture.project.ID,
		AccountID:      "bot",
		ConversationID: "conversation",
		ReplyToTweetID: "source-tweet",
		XUserID:        "author",
		Username:       "alice",
	}, &models.XTaskContext{
		TaskID:         meta.TaskID,
		ProjectID:      meta.ProjectID,
		AccountID:      meta.AccountID,
		ConversationID: meta.ConversationID,
		ReplyToTweetID: meta.ReplyToTweetID,
		XUserID:        meta.XUserID,
		Username:       meta.Username,
	})
	require.Eventually(t, func() bool {
		return len(fixture.api.Posts()) == 1
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"source-tweet|child completed"}, fixture.api.Posts())
	require.Equal(t, 1, fixture.mockLLM.CallCount())
}

func TestXAuthorizedMentionRuntimeCreateTaskClaimsWithContextAndRepliesOnce(t *testing.T) {
	fixture := newXRuntimeWorkerFixture(t)
	ctx := fixture.ctx
	require.NoError(t, fixture.xSvc.settingsRepo.SetMany(ctx, map[string]string{
		XSettingAccountID:       "bot",
		XSettingConfigurationID: "generation",
	}))
	fixture.xSvc.SetConfigurationID("generation")
	require.NoError(t, fixture.xSvc.authRepo.Create(ctx, &models.XAuthorizedUser{ProjectID: fixture.project.ID, XUserID: "author"}))

	admissionCh := make(chan xRuntimeTaskAdmissionObservation, 1)
	claimRelease := make(chan struct{})
	claimReleased := false
	defer func() {
		if !claimReleased {
			close(claimRelease)
		}
	}()
	fixture.worker.beforeOrdinaryTaskClaim = func(task models.Task) {
		observation := xRuntimeTaskAdmissionObservation{task: task}
		observation.stored, observation.err = fixture.taskRepo.GetByID(ctx, task.ID)
		if observation.err == nil {
			observation.meta, observation.err = fixture.xTaskContextRepo.GetByTaskID(ctx, task.ID)
		}
		admissionCh <- observation
		<-claimRelease
	}

	type actionResult struct {
		output  string
		handled bool
		isError bool
		err     error
	}
	runnerResultCh := make(chan actionResult, 1)
	fixture.xSvc.SetRuntime(nil, nil, nil, func(_ context.Context, req ChannelChatRunRequest) {
		result := actionResult{}
		if req.RuntimeTools == nil {
			result.err = errors.New("X runtime tools were not provided")
		} else {
			result.output, result.handled, result.isError, result.err = req.RuntimeTools.Executor(ctx, "create_task", json.RawMessage(`{"title":"Mention child","prompt":"complete from the mention"}`))
		}
		runnerResultCh <- result
	}, nil, nil, nil, nil)
	ok, err := fixture.xSvc.processMention(ctx, XTweet{ID: "20", Text: "@openvibely create a child", AuthorID: "author", ConversationID: "conversation"}, XUser{ID: "author", Username: "alice"})
	require.NoError(t, err)
	require.True(t, ok)
	select {
	case result := <-runnerResultCh:
		require.True(t, result.handled)
		require.False(t, result.isError)
		require.NoError(t, result.err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for X chat runner")
	}

	select {
	case observation := <-admissionCh:
		require.NoError(t, observation.err)
		require.Equal(t, models.TaskOriginX, observation.task.CreatedVia)
		require.NotNil(t, observation.stored)
		require.Equal(t, models.TaskOriginX, observation.stored.CreatedVia)
		require.NotNil(t, observation.meta, "X reply context must exist before worker claim")
		require.Equal(t, fixture.project.ID, observation.meta.ProjectID)
		require.Equal(t, "bot", observation.meta.AccountID)
		require.Equal(t, "conversation", observation.meta.ConversationID)
		require.Equal(t, "20", observation.meta.ReplyToTweetID)
		require.Equal(t, "author", observation.meta.XUserID)
		require.Equal(t, "alice", observation.meta.Username)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker claim admission")
	}
	close(claimRelease)
	claimReleased = true

	var child *models.Task
	require.Eventually(t, func() bool {
		tasks, listErr := fixture.taskRepo.ListByProject(ctx, fixture.project.ID, "")
		if listErr != nil {
			return false
		}
		for i := range tasks {
			if tasks[i].Category != models.CategoryChat {
				child = &tasks[i]
				return tasks[i].Status == models.StatusCompleted
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)
	require.NotNil(t, child)
	require.Equal(t, models.TaskOriginX, child.CreatedVia)
	require.Eventually(t, func() bool {
		posts := fixture.api.Posts()
		return len(posts) == 1 && posts[0] == "20|child completed"
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"20|child completed"}, fixture.api.Posts())
	require.Equal(t, 1, fixture.mockLLM.CallCount())
}

func TestXRuntimeCreateTaskMetadataFailureDoesNotAdmitTask(t *testing.T) {
	tests := []struct {
		name string
		kind string
	}{
		{name: "origin", kind: "origin"},
		{name: "context", kind: "context"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newXRuntimeWorkerFixture(t)
			if tt.kind == "origin" {
				require.NoError(t, fixture.db.Fixtures.FailXTaskOriginWrites(fixture.ctx))
			} else {
				require.NoError(t, fixture.db.Fixtures.FailXTaskContextWrites(fixture.ctx))
			}

			runtime := fixture.xSvc.RuntimeTools("parent-task", fixture.project.ID, "bot", "author", "conversation", "source-tweet", "alice")
			output, handled, isError, actionErr := runtime.Executor(fixture.ctx, "create_task", json.RawMessage(`{"title":"Child task","prompt":"must not run"}`))
			require.True(t, handled)
			require.True(t, isError)
			require.Error(t, actionErr)
			require.Contains(t, output, "Failed to create 1 task(s)")
			require.Contains(t, actionErr.Error(), "no tasks were persisted")

			tasks, err := fixture.taskRepo.ListByProject(fixture.ctx, fixture.project.ID, "")
			require.NoError(t, err)
			require.Empty(t, tasks)
			require.Equal(t, 0, fixture.worker.QueueSize())
			require.Equal(t, 0, fixture.worker.TotalRunning())
			require.Empty(t, fixture.api.Posts())
			require.Equal(t, 0, fixture.mockLLM.CallCount())
			select {
			case submitted := <-fixture.worker.Submitted():
				t.Fatalf("metadata failure submitted task %s", submitted.ID)
			default:
			}
		})
	}
}

func TestXRuntimeCreateTaskExplicitBacklogDoesNotAutoStart(t *testing.T) {
	fixture := newXRuntimeWorkerFixture(t)
	runtime := fixture.xSvc.RuntimeTools("parent-task", fixture.project.ID, "bot", "author", "conversation", "source-tweet", "alice")

	output, handled, isError, err := runtime.Executor(fixture.ctx, "create_task", json.RawMessage(`{"title":"Backlog task","prompt":"wait for a later start","category":"backlog"}`))
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "[TASK_ID:")

	tasks, err := fixture.taskRepo.ListByProject(fixture.ctx, fixture.project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, models.CategoryBacklog, tasks[0].Category)
	require.Equal(t, models.TaskOriginX, tasks[0].CreatedVia)
	meta, err := fixture.xTaskContextRepo.GetByTaskID(fixture.ctx, tasks[0].ID)
	require.NoError(t, err)
	require.NotNil(t, meta)
	require.Equal(t, "source-tweet", meta.ReplyToTweetID)
	require.Equal(t, 0, fixture.worker.QueueSize())
	require.Equal(t, 0, fixture.worker.TotalRunning())
	require.Empty(t, fixture.api.Posts())
	require.Equal(t, 0, fixture.mockLLM.CallCount())
	select {
	case submitted := <-fixture.worker.Submitted():
		t.Fatalf("explicit backlog task %s was submitted", submitted.ID)
	default:
	}
}

func TestXRuntimeCreateTaskUsesTrustedReplyContext(t *testing.T) {
	fixture := newXRuntimeWorkerFixture(t)
	runtime := fixture.xSvc.RuntimeTools("parent-task", fixture.project.ID, "bot", "author", "conversation", "source-tweet", "alice")

	output, handled, isError, err := runtime.Executor(fixture.ctx, "create_task", json.RawMessage(`{
		"title":"Trusted context task",
		"prompt":"keep the originating destination",
		"category":"backlog",
		"account_id":"attacker-account",
		"conversation_id":"attacker-conversation",
		"reply_to_tweet_id":"attacker-tweet",
		"x_user_id":"attacker-user",
		"username":"attacker"
	}`))
	require.True(t, handled)
	require.False(t, isError)
	require.NoError(t, err)
	require.Contains(t, output, "Trusted context task")

	tasks, err := fixture.taskRepo.ListByProject(fixture.ctx, fixture.project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	meta, err := fixture.xTaskContextRepo.GetByTaskID(fixture.ctx, tasks[0].ID)
	require.NoError(t, err)
	require.Equal(t, &models.XTaskContext{
		TaskID:         tasks[0].ID,
		ProjectID:      fixture.project.ID,
		AccountID:      "bot",
		ConversationID: "conversation",
		ReplyToTweetID: "source-tweet",
		XUserID:        "author",
		Username:       "alice",
	}, &models.XTaskContext{
		TaskID:         meta.TaskID,
		ProjectID:      meta.ProjectID,
		AccountID:      meta.AccountID,
		ConversationID: meta.ConversationID,
		ReplyToTweetID: meta.ReplyToTweetID,
		XUserID:        meta.XUserID,
		Username:       meta.Username,
	})
}

func TestXRuntimeCreateTaskRejectsInvalidReplyContextBeforeAdmission(t *testing.T) {
	tests := []struct {
		name           string
		accountID      string
		conversationID string
		want           string
	}{
		{name: "missing conversation", accountID: "bot", want: "X task reply context is incomplete"},
		{name: "different account", accountID: "other-account", conversationID: "conversation", want: "does not match the authenticated X account"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newXRuntimeWorkerFixture(t)
			runtime := fixture.xSvc.RuntimeTools("parent-task", fixture.project.ID, tt.accountID, "author", tt.conversationID, "source-tweet", "alice")

			output, handled, isError, actionErr := runtime.Executor(fixture.ctx, "create_task", json.RawMessage(`{"title":"Invalid context task","prompt":"must not run"}`))
			require.True(t, handled)
			require.True(t, isError)
			require.Error(t, actionErr)
			require.Contains(t, output, tt.want)
			require.Contains(t, actionErr.Error(), "no tasks were persisted")

			tasks, err := fixture.taskRepo.ListByProject(fixture.ctx, fixture.project.ID, "")
			require.NoError(t, err)
			require.Empty(t, tasks)
			require.Equal(t, 0, fixture.worker.QueueSize())
			require.Equal(t, 0, fixture.worker.TotalRunning())
			require.Empty(t, fixture.api.Posts())
			require.Equal(t, 0, fixture.mockLLM.CallCount())
		})
	}
}
