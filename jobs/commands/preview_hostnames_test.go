package commands

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmTypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/enums/region_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
)

const (
	testPreviewDomain = "*.x7f2q9.deploymentpreview.com"
	webHostname       = "web-k3m9qz.x7f2q9.deploymentpreview.com"
	apiHostname       = "api-k3m9qz.x7f2q9.deploymentpreview.com"
)

// fakePreviewACM has the organization's preview certificate in status
// ("": none).
type fakePreviewACM struct {
	status acmTypes.CertificateStatus
}

func (a fakePreviewACM) ListCertificates(context.Context, *acm.ListCertificatesInput, ...func(*acm.Options)) (*acm.ListCertificatesOutput, error) {
	out := &acm.ListCertificatesOutput{}
	if a.status != "" {
		out.CertificateSummaryList = []acmTypes.CertificateSummary{{CertificateArn: aws.String("arn:cert"), DomainName: aws.String(testPreviewDomain), Status: a.status}}
	}
	return out, nil
}

func (a fakePreviewACM) RequestCertificate(context.Context, *acm.RequestCertificateInput, ...func(*acm.Options)) (*acm.RequestCertificateOutput, error) {
	return &acm.RequestCertificateOutput{CertificateArn: aws.String("arn:cert")}, nil
}

func (a fakePreviewACM) DescribeCertificate(context.Context, *acm.DescribeCertificateInput, ...func(*acm.Options)) (*acm.DescribeCertificateOutput, error) {
	status := a.status
	if status == "" {
		status = acmTypes.CertificateStatusPendingValidation
	}
	return &acm.DescribeCertificateOutput{Certificate: &acmTypes.CertificateDetail{Status: status}}, nil
}

func (a fakePreviewACM) DeleteCertificate(context.Context, *acm.DeleteCertificateInput, ...func(*acm.Options)) (*acm.DeleteCertificateOutput, error) {
	return nil, errors.New("not expected")
}

// fakeHostnameServer is deployment-server's hostname report, the IAM grant,
// ACM and the probe, recording the calls.
type fakeHostnameServer struct {
	mu      sync.Mutex
	calls   []string
	reports []string // "<preview>|<hostname>|<distribution domain>"
	cert    acmTypes.CertificateStatus
	// notWritten are the hostnames deployment-server doesn't write; silent
	// those that never answer; reportErr fails the report of a hostname.
	notWritten, silent map[string]bool
	reportErr          map[string]error
}

func (s *fakeHostnameServer) record(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *fakeHostnameServer) hostnames() *agenttools.PreviewHostnames {
	return &agenttools.PreviewHostnames{
		GrantACM: func(context.Context) error { s.record("grant"); return nil },
		ACM: func(context.Context) (agenttools.PreviewACM, error) {
			s.record("acm")
			return fakePreviewACM{status: s.cert}, nil
		},
		ReportCertificate: func(string, string, string) (bool, error) {
			s.record("report certificate")
			return true, nil
		},
		ReportHostname: func(previewID, hostname, domain string) (bool, error) {
			s.record("report hostname")
			s.mu.Lock()
			s.reports = append(s.reports, previewID+"|"+hostname+"|"+domain)
			s.mu.Unlock()
			return !s.notWritten[hostname] && s.reportErr[hostname] == nil, s.reportErr[hostname]
		},
		Answers: func(_ context.Context, url string) error {
			if s.silent[strings.TrimPrefix(url, "https://")] {
				return errors.New("no such host")
			}
			return nil
		},
	}
}

func shortHostnameWaits(t *testing.T) {
	t.Helper()
	interval, limit := agenttools.PreviewHostnameProbeInterval, agenttools.PreviewHostnameAnswerLimit
	agenttools.PreviewHostnameProbeInterval, agenttools.PreviewHostnameAnswerLimit = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		agenttools.PreviewHostnameProbeInterval, agenttools.PreviewHostnameAnswerLimit = interval, limit
	})
}

func hostnamed(hostname string) agenttools.PreviewState {
	return agenttools.PreviewState{Hostname: hostname, CertificateDomain: testPreviewDomain}
}

// A round's stack is wired at its hostnames only when every site and backend
// of it got one and the certificate is ISSUED; otherwise every variable gets
// today's cloudfront.net value. A preview that answers at its hostname is
// served there (QA and its event name it, the verify tools accept both
// hosts); one that doesn't keeps its cloudfront.net URL — but a preview wired
// at its hostname that isn't served there, for any reason, fails its deploy
// naming why.
func TestQAStackHostnames(t *testing.T) {
	const (
		webHost = "https://" + webHostname
		apiHost = "https://" + apiHostname
		webCF   = "https://s-0-web.cloudfront.net"
		apiCF   = "https://b-1-api.cloudfront.net"
	)
	both := map[string]agenttools.PreviewState{"0-web": hostnamed(webHostname), "1-api": hostnamed(apiHostname)}
	for _, tc := range []struct {
		name       string
		ensured    map[string]agenttools.PreviewState
		cert       acmTypes.CertificateStatus
		notWritten map[string]bool
		silent     map[string]bool
		refused    map[string]bool
		reportErr  map[string]error
		ensureErr  map[string]error
		// wantSiteVar and wantOrigins are the wired variables; wantWeb and
		// wantAPI the QA_PREVIEWS URLs ("" for a failed preview: wantWebErr,
		// wantAPIErr).
		wantSiteVar, wantOrigins string
		wantWeb, wantAPI         string
		wantWebErr, wantAPIErr   string
		wantReports              []string
		wantNoCalls              bool
	}{
		{name: "wired", ensured: both, cert: acmTypes.CertificateStatusIssued,
			wantSiteVar: apiHost + "/v1", wantOrigins: webHost, wantWeb: webHost, wantAPI: apiHost,
			wantReports: []string{"backend-1-api|" + apiHostname + "|b-1-api.cloudfront.net", "site-0-web|" + webHostname + "|s-0-web.cloudfront.net"}},
		{name: "a backend without a hostname", ensured: map[string]agenttools.PreviewState{"0-web": hostnamed(webHostname), "1-api": {CertificateDomain: testPreviewDomain}},
			cert: acmTypes.CertificateStatusIssued, wantSiteVar: apiCF + "/v1", wantOrigins: webCF, wantWeb: webCF, wantAPI: apiCF, wantNoCalls: true},
		{name: "a site without a certificate domain", ensured: map[string]agenttools.PreviewState{"0-web": {Hostname: webHostname}, "1-api": hostnamed(apiHostname)},
			cert: acmTypes.CertificateStatusIssued, wantSiteVar: apiCF + "/v1", wantOrigins: webCF, wantWeb: webCF, wantAPI: apiCF, wantNoCalls: true},
		// The backend's record can't be looked up before the deploy, so the
		// stack isn't wired; its deploy's own lookup then finds its hostname,
		// but neither preview is served at one.
		{name: "a backend's lookup fails", ensured: both, cert: acmTypes.CertificateStatusIssued, ensureErr: map[string]error{"1-api": errors.New("connection reset")},
			wantSiteVar: apiCF + "/v1", wantOrigins: webCF, wantWeb: webCF, wantAPI: apiCF, wantNoCalls: true},
		{name: "a site's lookup fails", ensured: both, cert: acmTypes.CertificateStatusIssued, ensureErr: map[string]error{"0-web": errors.New("connection reset")},
			wantSiteVar: apiCF + "/v1", wantOrigins: webCF, wantWeb: webCF, wantAPI: apiCF, wantNoCalls: true},
		{name: "certificate pending", ensured: both, cert: acmTypes.CertificateStatusPendingValidation,
			wantSiteVar: apiCF + "/v1", wantOrigins: webCF, wantWeb: webCF, wantAPI: apiCF},
		{name: "wired, the backend never answers", ensured: both, cert: acmTypes.CertificateStatusIssued, silent: map[string]bool{apiHostname: true},
			wantSiteVar: apiHost + "/v1", wantOrigins: webHost, wantWeb: webHost, wantAPIErr: apiHost + " did not answer within 25 minutes (last try: no such host)",
			wantReports: []string{"backend-1-api|" + apiHostname + "|b-1-api.cloudfront.net", "site-0-web|" + webHostname + "|s-0-web.cloudfront.net"}},
		{name: "wired, the backend's record not written", ensured: both, cert: acmTypes.CertificateStatusIssued, notWritten: map[string]bool{apiHostname: true},
			wantSiteVar: apiHost + "/v1", wantOrigins: webHost, wantWeb: webHost, wantAPIErr: apiHost + " isn't served: deployment-server didn't write its DNS record",
			wantReports: []string{"backend-1-api|" + apiHostname + "|b-1-api.cloudfront.net", "site-0-web|" + webHostname + "|s-0-web.cloudfront.net"}},
		{name: "wired, the backend's report fails", ensured: both, cert: acmTypes.CertificateStatusIssued, reportErr: map[string]error{apiHostname: errors.New("i/o timeout")},
			wantSiteVar: apiHost + "/v1", wantOrigins: webHost, wantWeb: webHost, wantAPIErr: apiHost + " isn't served: reporting it to deployment-server failed: i/o timeout",
			wantReports: []string{"backend-1-api|" + apiHostname + "|b-1-api.cloudfront.net", "site-0-web|" + webHostname + "|s-0-web.cloudfront.net"}},
		{name: "wired, CloudFront refuses the backend's alias", ensured: both, cert: acmTypes.CertificateStatusIssued, refused: map[string]bool{"1-api": true},
			wantSiteVar: apiHost + "/v1", wantOrigins: webHost, wantWeb: webHost,
			wantAPIErr:  apiHost + " isn't served: its CloudFront distribution couldn't be given the hostname (CNAMEAlreadyExists: taken)",
			wantReports: []string{"site-0-web|" + webHostname + "|s-0-web.cloudfront.net"}},
		{name: "wired, CloudFront refuses the site's alias", ensured: both, cert: acmTypes.CertificateStatusIssued, refused: map[string]bool{"0-web": true},
			wantSiteVar: apiHost + "/v1", wantOrigins: webHost, wantAPI: apiHost,
			wantWebErr:  webHost + " isn't served: its CloudFront distribution couldn't be given the hostname (CNAMEAlreadyExists: taken)",
			wantReports: []string{"backend-1-api|" + apiHostname + "|b-1-api.cloudfront.net"}},
		{name: "wired, the site never answers", ensured: both, cert: acmTypes.CertificateStatusIssued, silent: map[string]bool{webHostname: true},
			wantSiteVar: apiHost + "/v1", wantOrigins: webHost, wantAPI: apiHost, wantWebErr: webHost + " did not answer within 25 minutes (last try: no such host)",
			wantReports: []string{"backend-1-api|" + apiHostname + "|b-1-api.cloudfront.net", "site-0-web|" + webHostname + "|s-0-web.cloudfront.net"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortHostnameWaits(t)
			rpc := recordTaskEvents(t)
			f := &fakeStackOps{sites: map[string]string{"0-web": "web"}, backends: map[string]string{"1-api": "api"},
				links:   []task_previews.StackLinkV1{webLink(urlVar("VITE_API_URL", "/v1"), originVar("CORS_ORIGINS", ","))},
				ensured: tc.ensured, refused: tc.refused, ensureErr: tc.ensureErr}
			stage, _, specs := stackStage(t, []string{"web", "api"}, []string{"0-web"}, []string{"1-api"}, f)
			server := &fakeHostnameServer{cert: tc.cert, notWritten: tc.notWritten, silent: tc.silent, reportErr: tc.reportErr}
			stage.hostnames = server.hostnames()
			jobs.SetParameterValue(stage.parameters, parameters_enums.JobID, "job-qa")
			stage.eventRound = 1
			if _, err := runStackRound(t, stage, 1); err != nil {
				t.Fatal(err)
			}
			if got := f.siteVars["0-web"]["VITE_API_URL"]; got != tc.wantSiteVar {
				t.Errorf("VITE_API_URL = %s, want %s", got, tc.wantSiteVar)
			}
			if got := f.backendVars["1-api"]["CORS_ORIGINS"]; got != tc.wantOrigins {
				t.Errorf("CORS_ORIGINS = %s, want %s", got, tc.wantOrigins)
			}
			previews := qaPreviews(t, (*specs)[0])
			if previews[0].URL != tc.wantWeb || previews[1].URL != tc.wantAPI || !strings.HasSuffix(previews[0].Error, tc.wantWebErr) ||
				!strings.HasSuffix(previews[1].Error, tc.wantAPIErr) || (tc.wantWebErr == "") != (previews[0].Error == "") || (tc.wantAPIErr == "") != (previews[1].Error == "") {
				t.Errorf("QA_PREVIEWS = %+v", previews)
			}
			if tc.wantAPI != "" && previews[1].HealthURL != tc.wantAPI+"/healthz" {
				t.Errorf("health URL = %s", previews[1].HealthURL)
			}
			// The events name the URL QA checks.
			urls := map[string]string{}
			for _, e := range sentEvents(t, rpc, "job-qa") {
				if p := e.PreviewDeploy; p != nil {
					urls[p.Kind] = p.URL + p.Error
				}
			}
			wantEvents := map[string]string{"site": tc.wantWeb, "backend": tc.wantAPI}
			if tc.wantAPIErr != "" {
				wantEvents["backend"] = tc.wantAPIErr
			}
			if tc.wantWebErr != "" {
				wantEvents["site"] = tc.wantWebErr
			}
			for kind, want := range wantEvents {
				if !strings.HasSuffix(urls[kind], want) {
					t.Errorf("%s event = %q, want %q", kind, urls[kind], want)
				}
			}
			hosts := strings.Join((*specs)[0].previewDeps.Record.Hosts(), ",")
			for _, u := range []string{tc.wantWeb, tc.wantAPI, webCF, apiCF} {
				if u != "" && !strings.Contains(hosts, strings.TrimPrefix(u, "https://")) {
					t.Errorf("the verify tools don't accept %s: %s", u, hosts)
				}
			}
			// A site served at its hostname waits there for its deploy's probe too.
			if tc.wantWeb == webHost {
				if got := (*specs)[0].previewDeps.Record.DeployProbe(webHost); got != "assets/app.js" {
					t.Errorf("probe at %s = %q, want the deploy's assets/app.js", webHost, got)
				}
			}
			sort.Strings(server.reports)
			if !reflect.DeepEqual(server.reports, tc.wantReports) {
				t.Errorf("reports = %v\nwant %v", server.reports, tc.wantReports)
			}
			if tc.wantNoCalls && len(server.calls) != 0 {
				t.Errorf("calls = %v, want no IAM, ACM or report call", server.calls)
			}
			if !tc.wantNoCalls && server.calls[0] != "grant" {
				t.Errorf("calls = %v, want the grant first", server.calls)
			}
		})
	}
}

// A site outside any stack uses its own hostname and, when it never answers,
// keeps its cloudfront.net URL.
func TestQAStackSingleSiteHostnameFallsBack(t *testing.T) {
	shortHostnameWaits(t)
	f := &fakeStackOps{sites: map[string]string{"0-web": "web"}, ensured: map[string]agenttools.PreviewState{"0-web": hostnamed(webHostname)}}
	stage, _, specs := stackStage(t, []string{"web"}, []string{"0-web"}, nil, f)
	for _, silent := range []bool{false, true} {
		server := &fakeHostnameServer{cert: acmTypes.CertificateStatusIssued, silent: map[string]bool{webHostname: silent}}
		stage.hostnames = server.hostnames()
		if _, err := runStackRound(t, stage, 1); err != nil {
			t.Fatal(err)
		}
		want := "https://" + webHostname
		if silent {
			want = "https://s-0-web.cloudfront.net"
		}
		if previews := qaPreviews(t, (*specs)[len(*specs)-1]); previews[0].URL != want || previews[0].Error != "" {
			t.Errorf("silent %v: QA_PREVIEWS = %+v", silent, previews)
		}
		if len(server.reports) != 1 {
			t.Errorf("silent %v: reports = %v", silent, server.reports)
		}
	}
}

// The Job's previews report their certificate and hostnames for its Task and
// Job: the hostname with the distribution's bare domain, within the 5-minute
// timeout; ACM is asked in us-east-1 without changing the Job's parameters,
// after the ACM policy's grant.
func TestNewPreviewHostnames(t *testing.T) {
	savedCert, savedHost, savedGrant, savedACM := reportPreviewCertificateRPC, reportPreviewHostnameRPC, grantPreviewACMAccess, buildPreviewACM
	t.Cleanup(func() {
		reportPreviewCertificateRPC, reportPreviewHostnameRPC, grantPreviewACMAccess, buildPreviewACM = savedCert, savedHost, savedGrant, savedACM
	})
	var mu sync.Mutex
	var calls []string
	var certArgs []task_previews.ReportPreviewCertificateArgsV1
	var hostArgs []task_previews.ReportPreviewHostnameArgsV1
	var timeouts []time.Duration
	reportPreviewCertificateRPC = func(org string, args task_previews.ReportPreviewCertificateArgsV1, timeout time.Duration) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		calls, certArgs, timeouts = append(calls, "report certificate "+org), append(certArgs, args), append(timeouts, timeout)
		return true, nil
	}
	reportPreviewHostnameRPC = func(org string, args task_previews.ReportPreviewHostnameArgsV1, timeout time.Duration) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		calls, hostArgs, timeouts = append(calls, "report hostname "+org), append(hostArgs, args), append(timeouts, timeout)
		return true, nil
	}
	grantPreviewACMAccess = func(map[string]interface{}) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, "grant")
		return errors.New("iam denied")
	}
	var acmRegion int64
	buildPreviewACM = func(p map[string]interface{}) (agenttools.PreviewACM, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, "acm")
		acmRegion, _ = jobs.GetParameterValue[int64](p, parameters_enums.CertificateRegion)
		return pendingWithRecordACM{}, nil
	}
	parameters := map[string]interface{}{}
	jobs.SetParameterValue(parameters, parameters_enums.JobID, "job-9")
	jobs.SetParameterValue[int64](parameters, parameters_enums.Region, 7)
	var logs lockedBuffer
	h := newPreviewHostnames(commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: "task-1"}, parameters, &logs)
	h.Answers = func(context.Context, string) error { return nil }

	if arn := h.IssuedCertificate(context.Background(), testPreviewDomain); arn != "" {
		t.Errorf("arn = %q for a pending certificate", arn)
	}
	if res := h.Activate(context.Background(), "p1", apiHostname, "D12AB.cloudfront.net."); !res.Answered {
		t.Errorf("activate = %+v", res)
	}
	if want := "grant,acm,report certificate org-1,report hostname org-1"; strings.Join(calls, ",") != want {
		t.Errorf("calls = %v, want %s", calls, want)
	}
	us, _ := region_enums.GetType("us-east-1")
	if region, _ := jobs.GetParameterValue[int64](parameters, parameters_enums.Region); acmRegion != int64(us) || region != 7 {
		t.Errorf("ACM region %d (want %d); the Job's region now %d", acmRegion, us, region)
	}
	wantCert := task_previews.ReportPreviewCertificateArgsV1{TaskID: "task-1", JobID: "job-9", CertificateDomain: testPreviewDomain,
		ValidationName: "_a1.x7f2q9.deploymentpreview.com.", ValidationValue: "_b2.acm-validations.aws."}
	wantHost := task_previews.ReportPreviewHostnameArgsV1{TaskID: "task-1", JobID: "job-9", PreviewID: "p1", Hostname: apiHostname, DistributionDomain: "d12ab.cloudfront.net"}
	if !reflect.DeepEqual(certArgs, []task_previews.ReportPreviewCertificateArgsV1{wantCert}) || !reflect.DeepEqual(hostArgs, []task_previews.ReportPreviewHostnameArgsV1{wantHost}) {
		t.Errorf("certificate reports %+v\nhostname reports %+v", certArgs, hostArgs)
	}
	if !reflect.DeepEqual(timeouts, []time.Duration{reportPreviewCertificateTimeout, 5 * time.Minute}) {
		t.Errorf("timeouts = %v", timeouts)
	}
	if encoded, _ := json.Marshal(logs.String()); strings.Contains(string(encoded), "acm-validations") {
		t.Errorf("the log carries the validation record: %s", logs.String())
	}
}

// pendingWithRecordACM has the preview certificate PENDING_VALIDATION with
// its validation record.
type pendingWithRecordACM struct{}

func (pendingWithRecordACM) ListCertificates(context.Context, *acm.ListCertificatesInput, ...func(*acm.Options)) (*acm.ListCertificatesOutput, error) {
	return &acm.ListCertificatesOutput{CertificateSummaryList: []acmTypes.CertificateSummary{{CertificateArn: aws.String("arn:cert"),
		DomainName: aws.String(testPreviewDomain), Status: acmTypes.CertificateStatusPendingValidation}}}, nil
}

func (pendingWithRecordACM) RequestCertificate(context.Context, *acm.RequestCertificateInput, ...func(*acm.Options)) (*acm.RequestCertificateOutput, error) {
	return nil, errors.New("not expected")
}

func (pendingWithRecordACM) DescribeCertificate(context.Context, *acm.DescribeCertificateInput, ...func(*acm.Options)) (*acm.DescribeCertificateOutput, error) {
	return &acm.DescribeCertificateOutput{Certificate: &acmTypes.CertificateDetail{Status: acmTypes.CertificateStatusPendingValidation,
		DomainValidationOptions: []acmTypes.DomainValidation{{ResourceRecord: &acmTypes.ResourceRecord{
			Name: aws.String("_a1.x7f2q9.deploymentpreview.com."), Value: aws.String("_b2.acm-validations.aws.")}}}}}, nil
}

func (pendingWithRecordACM) DeleteCertificate(context.Context, *acm.DeleteCertificateInput, ...func(*acm.Options)) (*acm.DeleteCertificateOutput, error) {
	return nil, errors.New("not expected")
}

// On the QA path before stacks, each backend is a single preview served at its
// own hostname: the round's backends report and wait for their hostnames
// together, not one after another, and QA and their events name the
// hostnames that answered.
func TestQABackendsWaitForTheirHostnamesTogether(t *testing.T) {
	shortHostnameWaits(t)
	rpc := recordTaskEvents(t)
	server := &fakeHostnameServer{cert: acmTypes.CertificateStatusIssued}
	h := server.hostnames()
	// Each report answers only once both backends' reports have arrived.
	var arrived sync.WaitGroup
	arrived.Add(2)
	report := h.ReportHostname
	h.ReportHostname = func(previewID, hostname, domain string) (bool, error) {
		arrived.Done()
		both := make(chan struct{})
		go func() { arrived.Wait(); close(both) }()
		select {
		case <-both:
			return report(previewID, hostname, domain)
		case <-time.After(2 * time.Second):
			return false, errors.New("the other backend's report never came")
		}
	}
	hostnames := map[string]string{"0-acme/api": apiHostname, "1-acme/auth": "auth-k3m9qz.x7f2q9.deploymentpreview.com"}
	parameters := map[string]interface{}{}
	jobs.SetParameterValue(parameters, parameters_enums.JobID, "job-qa")
	stage := &qaStage{
		stackDeployer: stackDeployer{
			ctx:        commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: "task-1", Entries: []tasks.RepositoryEntry{{Name: "acme/api"}, {Name: "acme/auth"}}},
			parameters: parameters,
			logsWriter: io.Discard,
			backends:   []string{"0-acme/api", "1-acme/auth"},
			eventRound: 1,
			webPreviewDeps: func(record *agenttools.PreviewRecord, _ *webPreviewDeploys) *agenttools.DeployWebServicePreviewDeps {
				return &agenttools.DeployWebServicePreviewDeps{LogsWriter: io.Discard, Record: record}
			},
		},
		// As the real deploy does: the hostname's activation starts under
		// the round's plan.
		deployBackend: func(ctx context.Context, deps agenttools.DeployWebServicePreviewDeps, repo string) (agenttools.WebServicePreviewDeployed, error) {
			id := "backend-" + repo
			url := stackHost("b", repo)
			if deps.HostnamePlan == nil {
				// Without one it activates before it returns.
				if alias := deps.Hostnames.Choose(ctx, hostnamed(hostnames[repo])); alias != nil &&
					deps.Hostnames.Activate(ctx, id, alias.Hostname, strings.TrimPrefix(url, "https://")).Answered {
					url = "https://" + alias.Hostname
				}
			} else if alias := deps.HostnamePlan.Choose(ctx, id, hostnamed(hostnames[repo])); alias != nil {
				deps.HostnamePlan.Start(id, alias.Hostname, strings.TrimPrefix(url, "https://"))
			}
			return agenttools.WebServicePreviewDeployed{URL: url, HealthURL: url + "/healthz", PreviewID: id}, nil
		},
	}
	record := agenttools.NewPreviewRecord(nil, io.Discard)
	backends, err := stage.deployBackends("QA round 1", &agenttools.DeployStaticSitePreviewDeps{Record: record, Hostnames: h})
	if err != nil {
		t.Fatal(err)
	}
	events := map[string]string{}
	for _, e := range sentEvents(t, rpc, "job-qa") {
		events[e.Repo] = e.PreviewDeploy.URL
	}
	for _, b := range backends {
		want := "https://" + hostnames[b.Repository]
		if b.URL != want || b.HealthURL != want+"/healthz" || b.Error != "" {
			t.Errorf("QA_BACKENDS entry = %+v, want %s", b, want)
		}
		if got := events[strings.TrimPrefix(b.Repository, b.Repository[:2])]; got != want {
			t.Errorf("%s event URL = %s, want %s", b.Repository, got, want)
		}
	}
	if len(server.reports) != 2 {
		t.Errorf("reports = %v", server.reports)
	}
	hosts := strings.Join(record.Hosts(), ",")
	for _, host := range []string{apiHostname, hostnames["1-acme/auth"], "b-0-acme-api.cloudfront.net"} {
		if !strings.Contains(hosts, host) {
			t.Errorf("the verify tools don't accept %s: %s", host, hosts)
		}
	}
}
