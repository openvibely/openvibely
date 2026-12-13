package update

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// Packaged update tests launch real app binaries with inherited environments.
	// Disable guest setup in both the parent and every restarted app/helper.
	if err := os.Setenv("OPENVIBELY_DISABLE_GUEST_SETUP", "true"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestGuestSetupDisabledInPackagedEnvironments(t *testing.T) {
	for name, env := range map[string][]string{
		"initial launch":        os.Environ(),
		"server restart":        envWithout("PORT", "OPENVIBELY_DESKTOP_CONFIG_FILE"),
		"macOS bundle relaunch": inheritedDarwinDesktopRelaunchEnvironment(),
	} {
		t.Run(name, func(t *testing.T) {
			for _, entry := range env {
				if entry == "OPENVIBELY_DISABLE_GUEST_SETUP=true" {
					return
				}
			}
			t.Fatal("packaged app environment must disable guest setup")
		})
	}
}
