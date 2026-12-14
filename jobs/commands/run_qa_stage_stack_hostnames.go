package commands

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/deployment-io/deployment-runner-kit/types"
	"github.com/deployment-io/deployment-runner/agenttools"
)

// THE STACK'S HOSTNAMES.
//
// A round's stack — the sites and backends of its connected pairs — is served
// at the hostnames deployment-server assigns only as a whole: when every one
// of them got a hostname, all under one certificate domain, and that
// certificate is ISSUED when the round decides, before anything is built.
// Each site is then built to call its backends at https://<backend hostname>
// and each backend allows https://<site hostname>; otherwise the whole stack
// keeps its cloudfront.net wiring and URLs, and none of it is served at a
// hostname. A wired preview not served at its hostname, for whatever reason,
// fails its deploy. A preview outside the stack uses
// its hostname on its own (agenttools.PreviewHostnames.Choose). Every
// preview's hostname is activated in the background as soon as its
// distribution carries it, and the round waits for them all together
// (finishHostnames) before its events name their URLs.

// shareHostnames makes previewDeps use the stack's one PreviewHostnames, so a
// Job grants itself ACM once and doesn't wait again for a hostname that
// already answered.
func (s *stackDeployer) shareHostnames(previewDeps *agenttools.DeployStaticSitePreviewDeps) {
	if s.hostnames == nil {
		s.hostnames = previewDeps.Hostnames
	}
	previewDeps.Hostnames = s.hostnames
}

// ensuredPreview is a stack preview's record, found or created before its
// deploy.
type ensuredPreview struct {
	preview   *qaStackPreview
	previewID string
	state     agenttools.PreviewState
}

// decideHostnames decides whether the round's stack is hostname-wired and
// fixes, on the round's plan, the hostname of each of its previews: theirs
// when it is. When it isn't, none of them is served at a hostname
// (withoutHostnames) — one whose record couldn't be looked up included, so its
// deploy's own lookup doesn't choose one. With no hostname or certificate
// domain on a record, nothing is asked of IAM or ACM.
func (r *qaStackRound) decideHostnames() {
	plan := r.siteDeps.HostnamePlan
	members := r.stackMembers()
	if plan == nil || r.siteDeps.Hostnames == nil || r.ops.ensureSite == nil || r.ops.ensureBackend == nil || len(members) == 0 {
		return
	}
	ensured, wired := r.ensureStack(members)
	domain := ""
	for _, e := range ensured {
		switch {
		case e.state.Hostname == "" || e.state.CertificateDomain == "":
			wired = false
		case domain == "":
			domain = e.state.CertificateDomain
		case domain != e.state.CertificateDomain:
			wired = false
		}
	}
	arn := ""
	if wired {
		arn = r.siteDeps.Hostnames.IssuedCertificate(r.ctx, domain)
		wired = arn != ""
	}
	if !wired {
		for _, m := range members {
			m.noHostname = true
		}
		return
	}
	for _, e := range ensured {
		e.preview.hostname = e.state.Hostname
		plan.Decide(e.previewID, &agenttools.PreviewHostname{Hostname: e.state.Hostname, CertificateArn: arn})
	}
	io.WriteString(r.stage.logsWriter, fmt.Sprintf("%s: the previews are wired at their hostnames\n", r.label))
}

// siteDepsFor is the round's site deps for a deploy of site: without
// hostnames for a stack member of a round not wired at them.
func (r *qaStackRound) siteDepsFor(site *qaStackPreview) agenttools.DeployStaticSitePreviewDeps {
	deps := r.siteDeps
	if site.noHostname {
		deps.Hostnames, deps.HostnamePlan = nil, nil
	}
	return deps
}

// ensureStack finds or creates the record of each of members; false when one
// failed (logged).
func (r *qaStackRound) ensureStack(members []*qaStackPreview) ([]ensuredPreview, bool) {
	var out []ensuredPreview
	ok := true
	for _, m := range members {
		var id string
		var state agenttools.PreviewState
		var err error
		if r.isSite(m) {
			id, state, err = r.ops.ensureSite(r.ctx, r.siteDeps, m.site)
		} else {
			id, state, err = r.ops.ensureBackend(r.ctx, r.webDeps, m.backend)
		}
		if err != nil || id == "" {
			io.WriteString(r.stage.logsWriter, fmt.Sprintf("%s: couldn't look up the preview of %s before its deploy (%v); the previews keep their cloudfront.net URLs\n", r.label, m.repository, err))
			ok = false
			continue
		}
		out = append(out, ensuredPreview{preview: m, previewID: id, state: state})
	}
	return out, ok
}

func (r *qaStackRound) isSite(p *qaStackPreview) bool {
	for _, s := range r.sites {
		if s == p {
			return true
		}
	}
	return false
}

// stackMembers are the sites, then the backends, of the round's connected
// pairs, each once.
func (r *qaStackRound) stackMembers() []*qaStackPreview {
	seen := map[*qaStackPreview]bool{}
	var sites, backends []*qaStackPreview
	for _, p := range r.pairs {
		if !p.connected() {
			continue
		}
		if !seen[p.site] {
			seen[p.site] = true
			sites = append(sites, p.site)
		}
		if !seen[p.backend] {
			seen[p.backend] = true
			backends = append(backends, p.backend)
		}
	}
	return append(sites, backends...)
}

// awaitHostname reports whether the deployed preview p (previewID) waits for
// its hostname, marking it so: one whose activation started, and every one
// the stack is wired at, whether or not its distribution took the hostname.
func (r *qaStackRound) awaitHostname(p *qaStackPreview, previewID string) bool {
	p.awaitsHostname = p.hostname != "" || r.siteDeps.HostnamePlan.Pending(previewID)
	return p.awaitsHostname
}

// finishHostnames waits for the hostname of every deployed preview that
// awaits one, backends first: one that answered is used from now on (its
// event and QA name it). One that isn't served at its hostname keeps its
// cloudfront.net URL — unless the stack is wired at its hostname, and then
// its deploy failed, for why (wiredHostnameError): its peers were built
// against that hostname. Only a user stop is an error.
func (r *qaStackRound) finishHostnames() error {
	for _, backend := range r.backends {
		if backend.err == "" && backend.awaitsHostname {
			if err := r.finishHostname(backend, qaPreviewBackend, backend.previewID); err != nil {
				return err
			}
		}
	}
	for _, site := range r.sites {
		if site.err == "" && site.awaitsHostname {
			if err := r.finishHostname(site, qaPreviewSite, r.siteIDs.get(site.repository)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *qaStackRound) finishHostname(p *qaStackPreview, kind, previewID string) error {
	hostname, res, ok := r.siteDeps.HostnamePlan.Wait(previewID)
	if !ok {
		hostname, res = p.hostname, agenttools.HostnameResult{Err: agenttools.ErrAliasRefused}
	}
	if r.stage.stopped() {
		return types.ErrJobStoppedByUser
	}
	what := "the preview of " + p.repository
	if kind == qaPreviewBackend {
		what = "the backend preview of " + p.repository
	}
	switch {
	case res.Answered:
		hostURL := "https://" + hostname
		if kind == qaPreviewBackend {
			p.healthURL = hostURL + strings.TrimPrefix(p.healthURL, p.url)
		}
		r.siteDeps.Record.AddURL(hostURL)
		// The same distribution: a fresh one's deploy probe guards both hosts.
		r.siteDeps.Record.ShareProbe(p.url, hostURL)
		p.url = hostURL
		io.WriteString(r.stage.logsWriter, fmt.Sprintf("%s: %s is served at %s\n", r.label, what, hostURL))
	case p.hostname != "":
		r.failHostname(p, kind, wiredHostnameError(p.hostname, res))
		return nil
	default:
		io.WriteString(r.stage.logsWriter, fmt.Sprintf("%s: %s keeps %s\n", r.label, what, p.url))
	}
	// As deployBackends and deploySites emit theirs: a backend's preview id
	// comes with its details.
	event := previewDeployResult{repo: r.stage.entryName(p.repository), kind: kind, url: p.url, details: p.details}
	if kind == qaPreviewSite {
		event.previewID, event.details = previewID, nil
	}
	r.stage.emitPreviewDeploy(event)
	if kind == qaPreviewBackend {
		r.startProbe(p)
	}
	return nil
}

// emitAwaitingBackends emits the event of every deployed backend still
// awaiting its hostname, at its cloudfront.net URL and without waiting for
// it: the round ends (a failed backend of an all-or-nothing round) before it
// collects its hostnames.
func (r *qaStackRound) emitAwaitingBackends() {
	for _, backend := range r.backends {
		if backend.err == "" && backend.awaitsHostname {
			backend.awaitsHostname = false
			r.stage.emitPreviewDeploy(previewDeployResult{repo: r.stage.entryName(backend.repository), kind: qaPreviewBackend, url: backend.url, details: backend.details})
		}
	}
}

// wiredHostnameError is why a preview wired at hostname isn't served there,
// as res ended: it didn't answer in time ("https://<hostname> did not answer
// within 25 minutes (last try: <error>)"), or its distribution didn't take the hostname, or
// deployment-server didn't write its record or couldn't be told it.
func wiredHostnameError(hostname string, res agenttools.HostnameResult) error {
	if res.Written && res.Err != nil {
		return res.Err
	}
	reason := res.Err
	if reason == nil {
		reason = errors.New("it didn't answer")
	}
	return fmt.Errorf("https://%s isn't served: %w", hostname, reason)
}

// failHostname fails the deploy of p, wired at its hostname, which didn't
// answer: its pairs lose their connection as a failed deploy's do.
func (r *qaStackRound) failHostname(p *qaStackPreview, kind string, err error) {
	if kind == qaPreviewBackend {
		r.backendDetails = p.details
	}
	r.fail(p, kind, err)
	r.backendDetails = nil
	if kind == qaPreviewSite {
		markSiteFailed(r.pairs, p)
		return
	}
	for _, pair := range r.pairs {
		if pair.backend == p && pair.linked() && (pair.reason == "" || pair.reason == qaWiringSingleOrigin) {
			pair.reason = qaWiringBackendFailed
		}
	}
}
