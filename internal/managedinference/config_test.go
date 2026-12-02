package managedinference

import "testing"

func TestWorkspaceCredentialUsesHostedSSOSetting(t *testing.T) {
	t.Setenv("AUTH_MODE", "")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-secret")
	for _, flag := range []string{"true", " TrUe ", "false", "", "1"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", flag)
			origin, token := WorkspaceCredential()
			if flag == "true" || flag == " TrUe " {
				if origin != Origin || token != "workspace-secret" {
					t.Fatal("hosted workspace credentials were not resolved")
				}
			} else if origin != "" || token != "" {
				t.Fatal("workspace credentials enabled outside hosted mode")
			}
		})
	}
}
