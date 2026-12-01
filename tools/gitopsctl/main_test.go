package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The real tree, copied, so the tests prove the tool against the actual files.
func copyTree(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	src := filepath.Join("..", "..")
	for _, r := range roots {
		err := filepath.WalkDir(filepath.Join(src, r), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(src, p)
			target := filepath.Join(dst, rel)
			if d.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			b, err := os.ReadFile(p) //nolint:gosec // test fixture
			if err != nil {
				return err
			}
			return os.WriteFile(target, b, 0o600)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // test
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCheckFlagsPlaceholdersInTheRealTree(t *testing.T) {
	root := copyTree(t)
	problems, err := check(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) == 0 {
		t.Fatal("expected placeholders in the unconfigured tree")
	}
}

func TestConfigureAndReleaseLeaveNothingUnset(t *testing.T) {
	root := copyTree(t)
	sopsBefore := read(t, root, "deploy/envs/prod/secrets.sops.yaml")

	if _, err := configure(root, "Some-Owner/SagarSetu", placeholderRepo, "129-146-1-2.sslip.io", placeholderDomain); err != nil {
		t.Fatal(err)
	}
	for _, env := range []string{"staging", "prod"} {
		if err := release(root, env, "sha-1a2b3c4"); err != nil {
			t.Fatal(err)
		}
	}
	problems, err := check(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Fatalf("still unset after configure + release:\n%s", strings.Join(problems, "\n"))
	}

	// Exact case for GitHub URLs and the signer identity, lowercase for GHCR.
	policy := read(t, root, "deploy/gitops/platform/policies/verify-images.yaml")
	if !strings.Contains(policy, "https://github.com/Some-Owner/SagarSetu/.github/workflows/images.yml@refs/heads/main") {
		t.Error("signer identity not rewritten with exact case")
	}
	if !strings.Contains(policy, `"ghcr.io/some-owner/sagarsetu/*"`) {
		t.Error("GHCR reference not lowercased")
	}
	if !strings.Contains(read(t, root, "deploy/gitops/platform/certificates.yaml"), "api.staging.129-146-1-2.sslip.io") {
		t.Error("domain not rewritten")
	}
	kust := read(t, root, "deploy/envs/staging/kustomization.yaml")
	if strings.Count(kust, "newTag: sha-1a2b3c4") != 3 {
		t.Errorf("job image tags not all updated:\n%s", kust)
	}
	if !strings.Contains(read(t, root, "deploy/envs/prod/release.yaml"), "  tag: sha-1a2b3c4") {
		t.Error("release.yaml tag not updated")
	}
	if read(t, root, "deploy/envs/prod/secrets.sops.yaml") != sopsBefore {
		t.Error("a SOPS file was modified (its MAC would break)")
	}

	// A later IP change replaces the previous domain.
	if _, err := configure(root, "", "", "10-0-0-9.sslip.io", "129-146-1-2.sslip.io"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, root, "deploy/gitops/platform/gateway.yaml"), "console.10-0-0-9.sslip.io") {
		t.Error("domain change not applied")
	}
}

func TestValidation(t *testing.T) {
	for _, bad := range []string{"owner", "owner/repo/x", "own er/repo"} {
		if repoRE.MatchString(bad) {
			t.Errorf("repo %q accepted", bad)
		}
	}
	for _, bad := range []string{"1.2.3.4", "UPPER.sslip.io", "-a.sslip.io", ""} {
		if domainRE.MatchString(bad) {
			t.Errorf("domain %q accepted", bad)
		}
	}
	for _, bad := range []string{"latest", "sha-xyz1234", "sha-123", "v1.0"} {
		if tagRE.MatchString(bad) {
			t.Errorf("tag %q accepted", bad)
		}
	}
}
