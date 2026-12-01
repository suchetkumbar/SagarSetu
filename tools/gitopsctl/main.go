// Command gitopsctl edits the GitOps tree's few environment-specific values,
// so they are never hand-edited in a dozen places:
//
//	gitopsctl configure -repo Owner/Repo -domain 1-2-3-4.sslip.io
//	    replaces the placeholders (gh-owner/gh-repo, example.invalid), or a
//	    previous value given with -from-repo / -from-domain (e.g. a new IP)
//	gitopsctl release -env staging -tag sha-1a2b3c4
//	    sets the image tag for every SagarSetu image in one environment
//	gitopsctl check
//	    fails if a placeholder or an unset tag would reach the cluster
//
// SOPS files are never touched: their MAC covers every value.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	placeholderRepo   = "gh-owner/gh-repo"
	placeholderOwner  = "gh-owner"
	placeholderDomain = "example.invalid"
	unsetTag          = "sha-unset"
)

// roots holds every file the placeholders may appear in.
var roots = []string{"deploy/gitops", "deploy/envs/staging", "deploy/envs/prod"}

var (
	repoRE   = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
	domainRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
	tagRE    = regexp.MustCompile(`^sha-[0-9a-f]{7,40}$`)
	envs     = map[string]bool{"staging": true, "prod": true}
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "configure":
		err = configureCmd(os.Args[2:])
	case "release":
		err = releaseCmd(os.Args[2:])
	case "check":
		var problems []string
		problems, err = check(".")
		for _, p := range problems {
			fmt.Println(p)
		}
		if err == nil && len(problems) > 0 {
			err = fmt.Errorf("%d problem(s)", len(problems))
		}
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gitopsctl:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: gitopsctl configure|release|check [flags]")
	os.Exit(2)
}

func configureCmd(args []string) error {
	fs := flag.NewFlagSet("configure", flag.ExitOnError)
	repo := fs.String("repo", "", "GitHub repository as Owner/Repo (exact case)")
	fromRepo := fs.String("from-repo", placeholderRepo, "value to replace")
	domain := fs.String("domain", "", "base domain, e.g. 1-2-3-4.sslip.io")
	fromDomain := fs.String("from-domain", placeholderDomain, "value to replace")
	_ = fs.Parse(args)
	if *repo == "" && *domain == "" {
		return errors.New("give -repo and/or -domain")
	}
	if *repo != "" && !repoRE.MatchString(*repo) {
		return fmt.Errorf("-repo %q is not Owner/Repo", *repo)
	}
	if *domain != "" && !domainRE.MatchString(*domain) {
		return fmt.Errorf("-domain %q is not a lowercase DNS name", *domain)
	}
	n, err := configure(".", *repo, *fromRepo, *domain, *fromDomain)
	if err != nil {
		return err
	}
	fmt.Printf("updated %d file(s)\n", n)
	return nil
}

// configure rewrites repo and domain references under root.
func configure(root, repo, fromRepo, domain, fromDomain string) (int, error) {
	var pairs []string
	if repo != "" {
		fromOwner := strings.ToLower(strings.SplitN(fromRepo, "/", 2)[0])
		owner := strings.ToLower(strings.SplitN(repo, "/", 2)[0])
		// Full repo first (exact case, for URLs and the signer identity),
		// then the bare owner (lowercase, for GHCR image names).
		pairs = append(pairs, "github.com/"+fromRepo, "github.com/"+repo, "ghcr.io/"+fromOwner+"/", "ghcr.io/"+owner+"/")
	}
	if domain != "" {
		pairs = append(pairs, "."+fromDomain, "."+domain)
	}
	r := strings.NewReplacer(pairs...)
	return rewrite(root, func(_ string, s string) string { return r.Replace(s) })
}

func releaseCmd(args []string) error {
	fs := flag.NewFlagSet("release", flag.ExitOnError)
	env := fs.String("env", "", "staging or prod")
	tag := fs.String("tag", "", "image tag, sha-<commit>")
	_ = fs.Parse(args)
	if !envs[*env] {
		return fmt.Errorf("-env must be staging or prod, not %q", *env)
	}
	if !tagRE.MatchString(*tag) {
		return fmt.Errorf("-tag %q is not sha-<hex commit>", *tag)
	}
	if err := release(".", *env, *tag); err != nil {
		return err
	}
	fmt.Printf("%s now deploys %s\n", *env, *tag)
	return nil
}

var (
	releaseTagRE = regexp.MustCompile(`(?m)^(  tag: )\S+$`)
	newTagRE     = regexp.MustCompile(`(newName: ghcr\.io/[^,}]+/sagarsetu/[a-z-]+, newTag: )[^,}\s]+`)
)

// release sets the tag in release.yaml (services) and kustomization.yaml (Jobs).
func release(root, env, tag string) error {
	dir := filepath.Join(root, "deploy", "envs", env)
	for file, re := range map[string]*regexp.Regexp{"release.yaml": releaseTagRE, "kustomization.yaml": newTagRE} {
		p := filepath.Join(dir, file)
		b, err := os.ReadFile(p) //nolint:gosec // fixed paths under the repo
		if err != nil {
			return err
		}
		if !re.Match(b) {
			return fmt.Errorf("%s: no image tag found to update", p)
		}
		out := re.ReplaceAll(b, []byte("${1}"+tag))
		if err := os.WriteFile(p, out, 0o644); err != nil { //nolint:gosec // repo file, normal permissions
			return err
		}
	}
	return nil
}

// check reports placeholders and unset tags.
func check(root string) ([]string, error) {
	var problems []string
	_, err := rewrite(root, func(path, s string) string {
		for _, p := range []string{"github.com/" + placeholderRepo, "ghcr.io/" + placeholderOwner + "/", "." + placeholderDomain, unsetTag} {
			if strings.Contains(s, p) {
				problems = append(problems, fmt.Sprintf("%s: still contains %q", filepath.ToSlash(path), p))
			}
		}
		return s
	})
	return problems, err
}

// rewrite applies f to every YAML file under the GitOps roots, except SOPS
// files, and writes the files that changed. It returns how many changed.
func rewrite(root string, f func(path, content string) string) (int, error) {
	changed := 0
	for _, r := range roots {
		err := filepath.WalkDir(filepath.Join(root, r), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".sops.yaml") {
				return nil
			}
			b, err := os.ReadFile(path) //nolint:gosec // walking the repo's own tree
			if err != nil {
				return err
			}
			out := f(path, string(b))
			if out == string(b) {
				return nil
			}
			changed++
			return os.WriteFile(path, []byte(out), 0o644) //nolint:gosec // repo file, normal permissions
		})
		if err != nil {
			return changed, err
		}
	}
	return changed, nil
}
