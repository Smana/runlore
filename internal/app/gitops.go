// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"k8s.io/client-go/dynamic"

	"github.com/Smana/runlore/internal/action"
	"github.com/Smana/runlore/internal/config"
	argoexec "github.com/Smana/runlore/internal/executor/argocd"
	fluxexec "github.com/Smana/runlore/internal/executor/flux"
	github "github.com/Smana/runlore/internal/forge/github"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/providers/gitops/argocd"
	"github.com/Smana/runlore/internal/providers/gitops/flux"
	"github.com/Smana/runlore/internal/whatchanged"
)

// BuildGitOps builds the GitOps provider for the configured engine (flux default).
// The differ clones the GitOps source repo over HTTPS; it authenticates private
// repos with the shared GitHub App installation token (the App needs contents:read
// on the source repo). A nil token source (no App configured) means public/local
// repos only.
func BuildGitOps(cfg *config.Config, dc dynamic.Interface, log *slog.Logger) providers.GitOpsProvider {
	return BuildGitOpsForEngine(cfg, GitopsEngine(cfg), dc, log)
}

// BuildGitOpsForEngine builds the GitOps provider for engine ("argocd" or "flux",
// defaulting any other value to "flux") using dc and cfg's forge/mirror settings.
func BuildGitOpsForEngine(cfg *config.Config, engine string, dc dynamic.Interface, log *slog.Logger) providers.GitOpsProvider {
	return BuildGitOpsForEngineWithWatchState(cfg, engine, dc, nil, log)
}

// BuildGitOpsForEngineWithWatchState builds the GitOps provider for engine
// ("argocd" or "flux", defaulting any other value to "flux") using dc, cfg's
// forge/mirror settings, and onState to report watch health transitions.
func BuildGitOpsForEngineWithWatchState(cfg *config.Config, engine string, dc dynamic.Interface, onState func(bool), log *slog.Logger) providers.GitOpsProvider {
	differ := buildGitOpsDiffer(cfg, log)
	if effectiveEngine(engine) == "argocd" {
		log.Info("gitops engine", "engine", "argocd")
		return argocd.New(argocd.NewDynamicReaderWithWatchState(dc, onState), differ)
	}
	log.Info("gitops engine", "engine", "flux")
	return flux.New(flux.NewDynamicReaderWithWatchState(dc, onState), differ)
}

// buildGitOpsDiffer builds the what_changed differ. Split out of BuildGitOps so
// the credential wiring is reachable by a test: BuildGitOps hands the differ to a
// provider that keeps it unexported, and either half of this wiring fails
// silently — an unset SSHRewriteHost leaves RunLore #495 unfixed, an unset
// TokenHost hands the credential to whatever host a repoURL names.
//
// The credential is CONFINED to the forge's own git host, and that is the point.
// A GitOps spec.source.repoURL is cluster state: in a shared cluster anyone who
// can create an Argo CD Application or a Flux GitRepository picks it, so an
// unconfined differ sends the forge credential wherever "repoURL:
// https://attacker.example/org/repo.git" points. Confinement takes away nothing
// an operator relies on — a forge credential authenticates only on its own forge,
// so every clone that succeeds today still succeeds, and the clones that stop
// carrying the token were only ever leaking it. Which host that is comes from
// forgeGitHost, whose one ambiguous input (a GHE API on an api.* subdomain) is a
// config-load failure rather than a guess, because guessing it wrong would
// withhold the credential from every GitOps repo and show up only as an empty
// what_changed.
//
// SSHRewriteHost is the same host for a narrower reason: the SSH→HTTPS rewrite
// turns a repoURL into a live HTTPS request, so it may only aim at the host the
// credential is for (see whatchanged.Differ.effectiveCloneURL). Both stay EMPTY
// when there is no credential at all — nothing to confine, and a rewrite with no
// token would trade go-git's SSH-agent path for an anonymous 401.
//
// The credential follows forge.provider (BuildCloneTokenSource), not the GitHub
// App alone. It was the App alone, which left a GitLab forge with no clone
// credential whatsoever: a private GitOps repo cloned ANONYMOUSLY and
// what_changed produced nothing for any object — the same silent severing catalog
// sync suffered, in the same shape, at a second seam.
// staticCloneTokenSource adapts a repo-agnostic ForgeToken to whatchanged.Differ's
// per-clone-URL TokenSource signature, preserving nil so callers without a
// credential stay anonymous and do not arm SSH-to-HTTPS rewriting.
func staticCloneTokenSource(tok ForgeToken) func(context.Context, string) (string, error) {
	if tok == nil {
		return nil
	}
	return func(ctx context.Context, _ string) (string, error) { return tok(ctx) }
}

// gitOpsCloneGitHost returns the ONE git host a gitops.clone.github_app
// credential may be sent to. Matches forgeGitHost for GitHub: an explicit
// git_host wins, else derived from api_url, else "github.com". Folds through
// asciiLowerHost so a non-ASCII host can never fold-match an ASCII clone URL.
func gitOpsCloneGitHost(ga *config.GitOpsCloneGitHubApp) string {
	if h := asciiLowerHost(strings.TrimSpace(ga.GitHost)); h != "" {
		return h
	}
	return githubGitHost(ga.APIURL)
}

// cloneURLOwner extracts the repository owner (the first path segment of an
// HTTP(S) "<scheme>://<host>/<owner>/<repo>" URL), or "" if the URL is not an
// HTTP(S) URL with a host, has fewer than two path segments, or contains path
// traversal / percent-encoded slash or dot segments.
func cloneURLOwner(cloneURL string) string {
	u, err := url.Parse(cloneURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return ""
	}
	if containsEncodedSlashOrDot(u.RawPath) {
		return ""
	}
	var segs []string
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return ""
		}
		segs = append(segs, seg)
	}
	if len(segs) < 2 {
		return ""
	}
	return segs[0]
}

// containsEncodedSlashOrDot reports whether rawPath contains percent-encoded
// '/' (%2f) or '.' (%2e) in any hex case.
func containsEncodedSlashOrDot(rawPath string) bool {
	for i := 0; i+2 < len(rawPath); i++ {
		if rawPath[i] == '%' && rawPath[i+1] == '2' {
			switch rawPath[i+2] {
			case 'e', 'E', 'f', 'F':
				return true
			}
		}
	}
	return false
}

// asciiLowerOwner lowercases s when every byte is 7-bit ASCII, or returns ""
// otherwise. Keeps GitHub owner routing ASCII-only so a non-ASCII path segment
// (e.g. "org-\u0130") can never Unicode-fold to a configured ASCII owner.
func asciiLowerOwner(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return ""
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// buildGitOpsCloneAppTokenSource builds a per-owner read-only (github.CloneRead)
// token source for gitops.clone.github_app. Missing or invalid private keys fail
// closed (returning a wrapped error on every call) and never fall back to
// cfg.Forge. An unlisted owner returns ("", nil) with a warning so public repos
// still clone anonymously without leaking another org's token or falling back.
func buildGitOpsCloneAppTokenSource(ga *config.GitOpsCloneGitHubApp, host string, log *slog.Logger) func(context.Context, string) (string, error) {
	env := strings.TrimSpace(ga.PrivateKeyEnv)
	if env == "" {
		err := errors.New("gitops.clone.github_app.private_key_env is empty")
		log.Warn("what_changed: dedicated clone GitHub App unavailable; failing closed", "err", err)
		return func(context.Context, string) (string, error) { return "", err }
	}
	envLabel := safeEnvLabel(env, "gitops.clone.github_app.private_key_env")
	pemData := os.Getenv(env)
	if pemData == "" {
		err := fmt.Errorf("gitops.clone.github_app: private key env %q is empty", envLabel)
		log.Warn("what_changed: dedicated clone GitHub App unavailable; failing closed", "env", envLabel, "err", err)
		return func(context.Context, string) (string, error) { return "", err }
	}
	key, err := github.ParsePrivateKey(pemData)
	if err != nil {
		wrapped := fmt.Errorf("gitops.clone.github_app: parse private key from %q: %w", envLabel, err)
		log.Warn("what_changed: dedicated clone GitHub App unavailable; failing closed", "env", envLabel, "err", wrapped)
		return func(context.Context, string) (string, error) { return "", wrapped }
	}

	byOwner := make(map[string]*github.AppTokenSource, len(ga.Installations))
	for _, inst := range ga.Installations {
		owner := asciiLowerOwner(strings.TrimSpace(inst.Owner))
		if owner == "" {
			continue
		}
		byOwner[owner] = github.NewAppTokenSource(ga.APIURL, ga.AppID, inst.InstallationID, key, github.CloneRead, log)
	}

	return func(ctx context.Context, cloneURL string) (string, error) {
		owner := cloneURLOwner(cloneURL)
		if key := asciiLowerOwner(owner); key != "" {
			if src := byOwner[key]; src != nil {
				return src.Token(ctx)
			}
		}
		log.Warn("what_changed: no gitops.clone.github_app installation configured for repository owner; cloning anonymously",
			"owner", owner, "git_host", host)
		return "", nil
	}
}

func buildGitOpsDiffer(cfg *config.Config, log *slog.Logger) *whatchanged.Differ {
	var differ *whatchanged.Differ
	if ga := cfg.GitOps.Clone.GitHubApp; ga != nil {
		host := gitOpsCloneGitHost(ga)
		differ = &whatchanged.Differ{
			TokenSource:    buildGitOpsCloneAppTokenSource(ga, host, log),
			TokenHost:      host,
			SSHRewriteHost: host,
			TokenOverHTTP:  isPlainHTTPURL(ga.APIURL),
		}
		log.Info("what_changed: dedicated read-only GitHub App clone credential confined to git host",
			"git_host", host, "installations", len(ga.Installations))
	} else {
		differ = &whatchanged.Differ{TokenSource: staticCloneTokenSource(BuildCloneTokenSource(cfg, log))}
		if differ.TokenSource != nil {
			host := forgeGitHost(cfg)
			differ.TokenHost, differ.SSHRewriteHost = host, host
			differ.TokenOverHTTP = forgeIsPlainHTTP(cfg)
			log.Info("what_changed: forge credential confined to the forge git host", "git_host", host)
		} else {
			log.Warn("what_changed: no forge credential; GitOps repos are cloned anonymously and SSH "+
				"repoURLs are not rewritten to HTTPS — change correlation stays empty for any private "+
				"repo, and for any GitOps object whose source is an SSH URL",
				"forge_provider", cfg.Forge.Provider)
		}
	}
	if cfg.GitOps.Mirror.IsEnabled() {
		if mc, err := whatchanged.NewMirrorCache(mirrorDir(cfg), cfg.GitOps.Mirror.Max); err != nil {
			log.Warn("gitops: mirror cache unavailable; falling back to clone-per-call", "err", err)
		} else {
			differ.Mirrors = mc
		}
	}
	return differ
}

// BuildExecutor returns the rung-2/3 action executor for the configured GitOps
// engine — the same engine switch as BuildGitOps, so the executor always
// matches the provider that proposed the target (an Argo Application action
// must never reach the Flux executor and vice versa).
func BuildExecutor(cfg *config.Config, dc dynamic.Interface) action.Executor {
	return BuildExecutorForEngine(GitopsEngine(cfg), dc)
}

// BuildExecutorForEngine returns the rung-2/3 action executor for engine
// ("argocd" or "flux", defaulting any other value to "flux"). A nil dc returns
// nil so callers never receive an executor backed by a nil dynamic client.
func BuildExecutorForEngine(engine string, dc dynamic.Interface) action.Executor {
	if dc == nil {
		return nil
	}
	if effectiveEngine(engine) == "argocd" {
		return argoexec.New(dc)
	}
	return fluxexec.New(dc)
}

// GitOpsFromKube builds the GitOps provider from the ambient kubeconfig (best-effort).
func GitOpsFromKube(cfg *config.Config, log *slog.Logger) providers.GitOpsProvider {
	return GitOpsFromKubeContext(cfg, "", log)
}

// GitOpsFromKubeContext builds the GitOps provider using the named kubeconfig
// context (empty uses the ambient kubeconfig / in-cluster config).
func GitOpsFromKubeContext(cfg *config.Config, kubeContext string, log *slog.Logger) providers.GitOpsProvider {
	restCfg, err := RestConfigForContext(kubeContext)
	if err != nil {
		log.Warn("no kube client; what-changed disabled", "err", err)
		return nil
	}
	dc, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		log.Warn("dynamic client unavailable; what-changed disabled", "err", err)
		return nil
	}
	return BuildGitOps(cfg, dc, log)
}
