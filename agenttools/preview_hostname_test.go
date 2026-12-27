package agenttools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmTypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	cloudfrontTypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
)

const (
	testCertDomain = "*.x7f2q9.deploymentpreview.com"
	testHostname   = "web-k3m9qz.x7f2q9.deploymentpreview.com"
	testCertArn    = "arn:aws:acm:us-east-1:1:certificate/issued"
)

// fakeHostnames fakes everything PreviewHostnames reaches: the IAM grant, ACM,
// the two report RPCs and the HTTPS probe, recording the calls in order.
type fakeHostnames struct {
	mu    sync.Mutex
	calls []string

	grantErr error
	// pages are what ListCertificates returns, page by page; details what
	// DescribeCertificate returns by ARN; requestArn RequestCertificate's ARN.
	pages      [][]acmTypes.CertificateSummary
	details    map[string]*acmTypes.CertificateDetail
	requestArn string
	requested  []*acm.RequestCertificateInput
	// noRecord hides the validation record of the first noRecord describes;
	// describes counts them. listErr fails ListCertificates; listed is the
	// statuses each list asked for. deleteErr fails DeleteCertificate by ARN.
	noRecord  int
	describes int
	listErr   error
	listed    [][]acmTypes.CertificateStatus
	deleteErr map[string]error

	certReports [][3]string
	// written and reportErr are ReportHostname's answer; hostReports its
	// calls, "<preview>|<hostname>|<domain>".
	written     bool
	reportErr   error
	hostReports []string
	// answerAfter is how many probes fail before one answers; -1 never.
	answerAfter int
	probes      int
	// probeErr, when set, is the error of the failed probe number n (from 1);
	// else "no such host".
	probeErr func(n int) error
}

func (f *fakeHostnames) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeHostnames) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.calls...)
}

func (f *fakeHostnames) ListCertificates(_ context.Context, in *acm.ListCertificatesInput, _ ...func(*acm.Options)) (*acm.ListCertificatesOutput, error) {
	f.record("list")
	f.mu.Lock()
	f.listed = append(f.listed, in.CertificateStatuses)
	f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	page := 0
	if in.NextToken != nil {
		fmt.Sscan(aws.ToString(in.NextToken), &page)
	}
	out := &acm.ListCertificatesOutput{}
	if page < len(f.pages) {
		out.CertificateSummaryList = f.pages[page]
	}
	if page+1 < len(f.pages) {
		out.NextToken = aws.String(fmt.Sprint(page + 1))
	}
	return out, nil
}

func (f *fakeHostnames) RequestCertificate(_ context.Context, in *acm.RequestCertificateInput, _ ...func(*acm.Options)) (*acm.RequestCertificateOutput, error) {
	f.record("request")
	f.requested = append(f.requested, in)
	return &acm.RequestCertificateOutput{CertificateArn: aws.String(f.requestArn)}, nil
}

func (f *fakeHostnames) DescribeCertificate(_ context.Context, in *acm.DescribeCertificateInput, _ ...func(*acm.Options)) (*acm.DescribeCertificateOutput, error) {
	f.record("describe")
	f.mu.Lock()
	f.describes++
	hide := f.describes <= f.noRecord
	f.mu.Unlock()
	d := f.details[aws.ToString(in.CertificateArn)]
	if hide && d != nil {
		copied := *d
		copied.DomainValidationOptions = nil
		for _, o := range d.DomainValidationOptions {
			o.ResourceRecord = nil
			copied.DomainValidationOptions = append(copied.DomainValidationOptions, o)
		}
		d = &copied
	}
	return &acm.DescribeCertificateOutput{Certificate: d}, nil
}

func (f *fakeHostnames) DeleteCertificate(_ context.Context, in *acm.DeleteCertificateInput, _ ...func(*acm.Options)) (*acm.DeleteCertificateOutput, error) {
	arn := aws.ToString(in.CertificateArn)
	f.record("delete " + arn)
	if err := f.deleteErr[arn]; err != nil {
		return nil, err
	}
	return &acm.DeleteCertificateOutput{}, nil
}

func (f *fakeHostnames) hostnames(logs io.Writer) *PreviewHostnames {
	return &PreviewHostnames{
		GrantACM: func(context.Context) error { f.record("grant"); return f.grantErr },
		ACM:      func(context.Context) (PreviewACM, error) { return f, nil },
		ReportCertificate: func(domain, name, value string) (bool, error) {
			f.record("report certificate")
			f.mu.Lock()
			f.certReports = append(f.certReports, [3]string{domain, name, value})
			f.mu.Unlock()
			return true, nil
		},
		ReportHostname: func(previewID, hostname, domain string) (bool, error) {
			f.record("report hostname")
			f.mu.Lock()
			f.hostReports = append(f.hostReports, previewID+"|"+hostname+"|"+domain)
			f.mu.Unlock()
			return f.written, f.reportErr
		},
		Answers: func(context.Context, string) error {
			f.record("probe")
			f.mu.Lock()
			defer f.mu.Unlock()
			f.probes++
			if f.answerAfter < 0 || f.probes <= f.answerAfter {
				if f.probeErr != nil {
					return f.probeErr(f.probes)
				}
				return errors.New("no such host")
			}
			return nil
		},
		Logs: logs,
	}
}

// issuedFakes are fakes whose certificate for testCertDomain is ISSUED and
// whose hostnames are written and answer at once.
func issuedFakes() *fakeHostnames {
	return &fakeHostnames{written: true,
		pages: [][]acmTypes.CertificateSummary{{{CertificateArn: aws.String(testCertArn), DomainName: aws.String(testCertDomain), Status: acmTypes.CertificateStatusIssued}}}}
}

// fastHostnameProbes makes a hostname's probes 1ms apart for at most limit.
func fastHostnameProbes(t *testing.T, limit time.Duration) {
	t.Helper()
	interval, saved := PreviewHostnameProbeInterval, PreviewHostnameAnswerLimit
	PreviewHostnameProbeInterval, PreviewHostnameAnswerLimit = time.Millisecond, limit
	t.Cleanup(func() { PreviewHostnameProbeInterval, PreviewHostnameAnswerLimit = interval, saved })
}

// hostnameWaitLogStep makes a hostname still not answering logged every step.
func hostnameWaitLogStep(t *testing.T, step time.Duration) {
	t.Helper()
	saved := PreviewHostnameWaitLogStep
	PreviewHostnameWaitLogStep = step
	t.Cleanup(func() { PreviewHostnameWaitLogStep = saved })
}

func summary(arn, domain string, status acmTypes.CertificateStatus) acmTypes.CertificateSummary {
	return acmTypes.CertificateSummary{CertificateArn: aws.String(arn), DomainName: aws.String(domain), Status: status}
}

func pendingDetail(record bool) *acmTypes.CertificateDetail {
	d := &acmTypes.CertificateDetail{Status: acmTypes.CertificateStatusPendingValidation,
		DomainValidationOptions: []acmTypes.DomainValidation{{DomainName: aws.String(testCertDomain)}}}
	if record {
		d.DomainValidationOptions[0].ResourceRecord = &acmTypes.ResourceRecord{
			Name: aws.String("_3f1a.x7f2q9.deploymentpreview.com."), Value: aws.String("_9b2c.acm-validations.aws."), Type: acmTypes.RecordTypeCname}
	}
	return d
}

// The organization's certificate is found (ISSUED preferred, on any page) or
// requested exactly so; its validation record is reported only while it is
// PENDING_VALIDATION and ACM shows one; it is never waited for.
func TestPreviewCertificate(t *testing.T) {
	wantRequest := &acm.RequestCertificateInput{
		DomainName:       aws.String(testCertDomain),
		ValidationMethod: acmTypes.ValidationMethodDns,
		KeyAlgorithm:     acmTypes.KeyAlgorithmRsa2048,
		Options:          &acmTypes.CertificateOptions{CertificateTransparencyLoggingPreference: acmTypes.CertificateTransparencyLoggingPreferenceEnabled},
		IdempotencyToken: aws.String("663b61696a79d4bde31b6ca957ee81b2"),
	}
	wantReport := [][3]string{{testCertDomain, "_3f1a.x7f2q9.deploymentpreview.com.", "_9b2c.acm-validations.aws."}}
	for _, tc := range []struct {
		name        string
		fakes       *fakeHostnames
		wantArn     string
		wantRequest bool
		wantReports [][3]string
		wantCalls   string
	}{
		{name: "issued preferred over pending, on a later page",
			fakes: &fakeHostnames{pages: [][]acmTypes.CertificateSummary{
				{summary("arn:pending", testCertDomain, acmTypes.CertificateStatusPendingValidation), summary("arn:other", "*.other.deploymentpreview.com", acmTypes.CertificateStatusIssued)},
				{summary(testCertArn, testCertDomain, acmTypes.CertificateStatusIssued)}}},
			wantArn: testCertArn, wantCalls: "grant,list,list"},
		{name: "pending with its record: reported as ACM gives it",
			fakes: &fakeHostnames{pages: [][]acmTypes.CertificateSummary{{summary("arn:pending", testCertDomain, acmTypes.CertificateStatusPendingValidation)}},
				details: map[string]*acmTypes.CertificateDetail{"arn:pending": pendingDetail(true)}},
			wantReports: wantReport, wantCalls: "grant,list,describe,report certificate"},
		{name: "pending before ACM shows its record: nothing reported",
			fakes: &fakeHostnames{pages: [][]acmTypes.CertificateSummary{{summary("arn:pending", testCertDomain, acmTypes.CertificateStatusPendingValidation)}},
				details: map[string]*acmTypes.CertificateDetail{"arn:pending": pendingDetail(false)}},
			wantCalls: "grant,list,describe"},
		{name: "pending since issued",
			fakes: &fakeHostnames{pages: [][]acmTypes.CertificateSummary{{summary("arn:pending", testCertDomain, acmTypes.CertificateStatusPendingValidation)}},
				details: map[string]*acmTypes.CertificateDetail{"arn:pending": {Status: acmTypes.CertificateStatusIssued}}},
			wantArn: "arn:pending", wantCalls: "grant,list,describe"},
		{name: "none: requested",
			fakes:       &fakeHostnames{requestArn: "arn:new", details: map[string]*acmTypes.CertificateDetail{"arn:new": pendingDetail(true)}},
			wantRequest: true, wantReports: wantReport, wantCalls: "grant,list,request,describe,report certificate"},
		{name: "failed and timed out aren't counted: replaced",
			fakes: &fakeHostnames{pages: [][]acmTypes.CertificateSummary{{
				summary("arn:failed", testCertDomain, acmTypes.CertificateStatusFailed),
				summary("arn:timed-out", testCertDomain, acmTypes.CertificateStatusValidationTimedOut)}},
				requestArn: "arn:new", details: map[string]*acmTypes.CertificateDetail{"arn:new": pendingDetail(true)}},
			wantRequest: true, wantReports: wantReport, wantCalls: "grant,list,request,describe,report certificate"},
		{name: "the request within the hour of a failed one returns it: nothing reported",
			fakes:       &fakeHostnames{requestArn: "arn:failed", details: map[string]*acmTypes.CertificateDetail{"arn:failed": {Status: acmTypes.CertificateStatusFailed}}},
			wantRequest: true, wantCalls: "grant,list,request,describe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fakes
			if arn := f.hostnames(io.Discard).IssuedCertificate(context.Background(), testCertDomain); arn != tc.wantArn {
				t.Errorf("arn = %q, want %q", arn, tc.wantArn)
			}
			if got := strings.Join(f.callList(), ","); got != tc.wantCalls {
				t.Errorf("calls = %s, want %s", got, tc.wantCalls)
			}
			if tc.wantRequest != (len(f.requested) == 1) || (tc.wantRequest && !reflect.DeepEqual(f.requested[0], wantRequest)) {
				t.Errorf("requested = %+v", f.requested)
			}
			if !reflect.DeepEqual(f.certReports, tc.wantReports) {
				t.Errorf("certificate reports = %v, want %v", f.certReports, tc.wantReports)
			}
		})
	}
}

// The ACM policy is granted once per Job, before its first ACM call; a grant
// that fails is logged and the certificate is still looked for. An ISSUED
// certificate isn't looked for again.
func TestPreviewCertificateGrant(t *testing.T) {
	for _, grantErr := range []error{nil, errors.New("iam: AccessDenied")} {
		f := &fakeHostnames{grantErr: grantErr, pages: [][]acmTypes.CertificateSummary{{summary("arn:pending", testCertDomain, acmTypes.CertificateStatusPendingValidation)}},
			details: map[string]*acmTypes.CertificateDetail{"arn:pending": pendingDetail(false)}}
		var logs syncBuffer
		h := f.hostnames(&logs)
		h.IssuedCertificate(context.Background(), testCertDomain)
		f.details["arn:pending"] = &acmTypes.CertificateDetail{Status: acmTypes.CertificateStatusIssued}
		if arn := h.IssuedCertificate(context.Background(), testCertDomain); arn != "arn:pending" {
			t.Errorf("grant error %v: arn = %q", grantErr, arn)
		}
		h.IssuedCertificate(context.Background(), testCertDomain)
		if got := strings.Join(f.callList(), ","); got != "grant,list,describe,list,describe" {
			t.Errorf("grant error %v: calls = %s", grantErr, got)
		}
		if logged := strings.Contains(logs.String(), "could not grant this runner the ACM permissions"); logged != (grantErr != nil) {
			t.Errorf("grant error %v: log = %q", grantErr, logs.String())
		}
	}
}

// Without a hostname or a certificate domain on record nothing is asked of
// IAM, ACM or deployment-server; with both and an ISSUED certificate the
// preview uses its hostname.
func TestChoosePreviewHostname(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing PreviewState
		want     *PreviewHostname
	}{
		{name: "no hostname", existing: PreviewState{CertificateDomain: testCertDomain}},
		{name: "no certificate domain", existing: PreviewState{Hostname: testHostname}},
		{name: "both", existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}, want: &PreviewHostname{Hostname: testHostname, CertificateArn: testCertArn}},
	} {
		f := issuedFakes()
		got := f.hostnames(io.Discard).Choose(context.Background(), tc.existing)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
		if tc.want == nil && len(f.callList()) != 0 {
			t.Errorf("%s: calls = %v, want none", tc.name, f.callList())
		}
	}
	if (*PreviewHostnames)(nil).Choose(context.Background(), PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}) != nil {
		t.Error("no hostnames chose one")
	}
}

// The hostname is reported with the distribution's bare domain, and nothing
// reaches the hostname before its record is written; then it is probed until
// it answers, for at most the limit.
func TestActivatePreviewHostname(t *testing.T) {
	fastHostnameProbes(t, 50*time.Millisecond)
	for _, tc := range []struct {
		name        string
		fakes       *fakeHostnames
		want        HostnameResult
		wantErr     string
		wantCalls   string
		wantAtLeast int // probes
	}{
		{name: "answers on the third probe", fakes: &fakeHostnames{written: true, answerAfter: 2},
			want: HostnameResult{Written: true, Answered: true}, wantCalls: "report hostname,probe,probe,probe"},
		{name: "not written: never probed", fakes: &fakeHostnames{written: false},
			wantErr: "deployment-server didn't write its DNS record", wantCalls: "report hostname"},
		{name: "report failed: never probed", fakes: &fakeHostnames{reportErr: errors.New("i/o timeout")},
			wantErr: "i/o timeout", wantCalls: "report hostname"},
		{name: "never answers", fakes: &fakeHostnames{written: true, answerAfter: -1},
			want: HostnameResult{Written: true}, wantErr: "https://" + testHostname + " did not answer within 25 minutes (last try: no such host)", wantAtLeast: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fakes
			var logs syncBuffer
			h := f.hostnames(&logs)
			got := h.Activate(context.Background(), "p1", testHostname, "D1A2.CloudFront.net.")
			if got.Written != tc.want.Written || got.Answered != tc.want.Answered || (tc.wantErr == "") != (got.Err == nil) ||
				(got.Err != nil && got.Err.Error() != tc.wantErr && !strings.Contains(got.Err.Error(), tc.wantErr)) {
				t.Errorf("result = %+v, want %+v and error %q", got, tc.want, tc.wantErr)
			}
			if want := []string{"p1|" + testHostname + "|d1a2.cloudfront.net"}; !reflect.DeepEqual(f.hostReports, want) {
				t.Errorf("reports = %v, want %v", f.hostReports, want)
			}
			calls := f.callList()
			if tc.wantCalls != "" && strings.Join(calls, ",") != tc.wantCalls {
				t.Errorf("calls = %v, want %s", calls, tc.wantCalls)
			}
			if calls[0] != "report hostname" || f.probes < tc.wantAtLeast {
				t.Errorf("calls = %v", calls)
			}
			if got.Answered {
				// Answered in this Job: a later deploy doesn't wait again.
				if again := h.Activate(context.Background(), "p1", testHostname, "d1a2.cloudfront.net"); !again.Answered || len(f.hostReports) != 1 {
					t.Errorf("again = %+v, reports %v", again, f.hostReports)
				}
			}
		})
	}
}

// A round's hostnames are reported together and wait together: no report
// returns until all three were sent, and two that never answer both give up
// within one limit, probing at the same time.
func TestPreviewHostnamePlanActivatesTogether(t *testing.T) {
	limit := 300 * time.Millisecond
	fastHostnameProbes(t, limit)
	var mu sync.Mutex
	arrived := 0
	allSent := make(chan struct{})
	inFlight, maxInFlight := 0, 0
	h := &PreviewHostnames{
		ReportHostname: func(previewID, hostname, domain string) (bool, error) {
			mu.Lock()
			arrived++
			if arrived == 3 {
				close(allSent)
			}
			mu.Unlock()
			select {
			case <-allSent:
				return true, nil
			case <-time.After(5 * time.Second):
				return false, errors.New("the reports were sent one after another")
			}
		},
		Answers: func(_ context.Context, url string) error {
			if strings.HasPrefix(url, "https://ok.") {
				return nil
			}
			mu.Lock()
			inFlight++
			if inFlight > maxInFlight {
				maxInFlight = inFlight
			}
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			inFlight--
			mu.Unlock()
			return errors.New("no answer")
		},
	}
	plan := NewPreviewHostnamePlan(context.Background(), h)
	started := time.Now()
	plan.Start("p1", "ok.x.deploymentpreview.com", "d1.cloudfront.net")
	plan.Start("p2", "slow-a.x.deploymentpreview.com", "d2.cloudfront.net")
	plan.Start("p3", "slow-b.x.deploymentpreview.com", "d3.cloudfront.net")
	plan.Start("p1", "ok.x.deploymentpreview.com", "d1.cloudfront.net") // once per preview
	if !plan.Pending("p2") || plan.Pending("p4") {
		t.Error("Pending is wrong")
	}
	if _, res, ok := plan.Wait("p1"); !ok || !res.Answered {
		t.Errorf("p1 = %+v, %v", res, ok)
	}
	for _, id := range []string{"p2", "p3"} {
		hostname, res, ok := plan.Wait(id)
		if !ok || !res.Written || res.Answered || res.Err == nil || res.Err.Error() != "https://"+hostname+" did not answer within 25 minutes (last try: no answer)" {
			t.Errorf("%s = %s %+v, %v", id, hostname, res, ok)
		}
	}
	if elapsed := time.Since(started); elapsed > limit+limit/2 {
		t.Errorf("the two waits took %s, one after another (limit %s)", elapsed, limit)
	}
	if maxInFlight < 2 {
		t.Errorf("at most %d probe at a time", maxInFlight)
	}
	if _, _, ok := plan.Wait("p4"); ok {
		t.Error("a preview with no activation waited")
	}
}

func aliasOf(c *cloudfrontTypes.DistributionConfig) string {
	if c.Aliases == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%d:%s", aws.ToInt32(c.Aliases.Quantity), strings.Join(c.Aliases.Items, ","))
}

func checkViewerCertificate(t *testing.T, what string, c *cloudfrontTypes.DistributionConfig) {
	t.Helper()
	want := &cloudfrontTypes.ViewerCertificate{ACMCertificateArn: aws.String(testCertArn), SSLSupportMethod: cloudfrontTypes.SSLSupportMethodSniOnly,
		MinimumProtocolVersion: cloudfrontTypes.MinimumProtocolVersionTLSv122021}
	if !reflect.DeepEqual(c.ViewerCertificate, want) {
		t.Errorf("%s: viewer certificate = %+v", what, c.ViewerCertificate)
	}
	if c.IsIPV6Enabled != nil {
		t.Errorf("%s: IPv6 changed to %v", what, *c.IsIPV6Enabled)
	}
}

var testAlias = &PreviewHostname{Hostname: testHostname, CertificateArn: testCertArn}

// A static site's new distribution is created serving its hostname; CloudFront
// refusing that (CNAMEAlreadyExists) creates it without.
func TestStaticPreviewDistributionCreatedWithItsAlias(t *testing.T) {
	in := StaticPreviewDeployInput{OrgID: "o", PreviewID: "p1", Region: "us-east-1", IsSPA: true, Alias: testAlias}
	fake := &fakeCloudfront{}
	_, aliasErr, err := deployAliasedPreviewDistribution(fake, in, aws.String("o-p1.s3.amazonaws.com"), io.Discard)
	if err != nil || aliasErr != nil {
		t.Fatalf("alias err %v, err %v", aliasErr, err)
	}
	if got := aliasOf(fake.createdDist); got != "1:"+testHostname {
		t.Errorf("aliases = %s", got)
	}
	checkViewerCertificate(t, "created", fake.createdDist)

	fake = &fakeCloudfront{createErrs: []error{&cloudfrontTypes.CNAMEAlreadyExists{Message: aws.String("taken")}}}
	var logs syncBuffer
	dist, aliasErr, err := deployAliasedPreviewDistribution(fake, in, aws.String("o-p1.s3.amazonaws.com"), &logs)
	var taken *cloudfrontTypes.CNAMEAlreadyExists
	if err != nil || !errors.As(aliasErr, &taken) || dist == nil {
		t.Fatalf("CNAMEAlreadyExists: dist %v, alias err %v, err %v", dist, aliasErr, err)
	}
	if fake.distCreates != 2 || fake.createdDist.Aliases != nil || fake.createdDist.ViewerCertificate != nil {
		t.Errorf("creates %d, last aliases %s, certificate %+v", fake.distCreates, aliasOf(fake.createdDist), fake.createdDist.ViewerCertificate)
	}
	if !strings.Contains(logs.String(), "creating it at its cloudfront.net domain only") {
		t.Errorf("logs = %q", logs.String())
	}
}

// A reused static-site distribution gets the hostname beside any alias it has;
// with no hostname its aliases are never removed; a refused update falls back
// to the routing alone.
func TestStaticPreviewDistributionReconcileAlias(t *testing.T) {
	withAliases := func(items ...string) *cloudfrontTypes.DistributionConfig {
		c := distConfig(nil, spaErrorResponses())
		c.Aliases = &cloudfrontTypes.Aliases{Quantity: aws.Int32(int32(len(items))), Items: items}
		return c
	}
	in := StaticPreviewDeployInput{PreviewID: "p1", ExistingDistID: "E1", IsSPA: true, Alias: testAlias}

	fake := &fakeCloudfront{distETag: "etag-7", distConfig: withAliases("old.example.com")}
	_, aliasErr, err := deployAliasedPreviewDistribution(fake, in, nil, io.Discard)
	if err != nil || aliasErr != nil || len(fake.updates) != 1 {
		t.Fatalf("alias err %v, err %v, updates %d", aliasErr, err, len(fake.updates))
	}
	if got := aliasOf(fake.updates[0].DistributionConfig); got != "2:old.example.com,"+testHostname {
		t.Errorf("aliases = %s", got)
	}
	checkViewerCertificate(t, "reconciled", fake.updates[0].DistributionConfig)

	// Already serving it: nothing to update, still aliased.
	fake = &fakeCloudfront{distConfig: withAliases(testHostname)}
	fake.distConfig.ViewerCertificate = &cloudfrontTypes.ViewerCertificate{ACMCertificateArn: aws.String(testCertArn),
		SSLSupportMethod: cloudfrontTypes.SSLSupportMethodSniOnly, MinimumProtocolVersion: cloudfrontTypes.MinimumProtocolVersionTLSv122021}
	if _, aliasErr, err := deployAliasedPreviewDistribution(fake, in, nil, io.Discard); err != nil || aliasErr != nil || len(fake.updates) != 0 {
		t.Errorf("already aliased: alias err %v, err %v, updates %d", aliasErr, err, len(fake.updates))
	}

	// No hostname this time: the alias stays.
	fake = &fakeCloudfront{distConfig: withAliases(testHostname)}
	fake.distConfig.CustomErrorResponses = nil
	noAlias := in
	noAlias.Alias = nil
	if _, aliasErr, err := deployAliasedPreviewDistribution(fake, noAlias, nil, io.Discard); err != nil || aliasErr != nil || len(fake.updates) != 1 ||
		aliasOf(fake.updates[0].DistributionConfig) != "1:"+testHostname {
		t.Errorf("no hostname: alias err %v, err %v, updates %+v", aliasErr, err, fake.updates)
	}

	// Refused: the routing still updated, without the alias.
	fake = &fakeCloudfront{distConfig: distConfig(nil, nil), updateErrs: []error{&cloudfrontTypes.CNAMEAlreadyExists{Message: aws.String("taken")}}}
	_, aliasErr, err = deployAliasedPreviewDistribution(fake, in, nil, io.Discard)
	var taken *cloudfrontTypes.CNAMEAlreadyExists
	if err != nil || !errors.As(aliasErr, &taken) || len(fake.updates) != 2 || !hasSPAResponses(fake.updates[1].DistributionConfig) {
		t.Errorf("refused: alias err %v, err %v, updates %d", aliasErr, err, len(fake.updates))
	}
}

// A backend's new distribution is created serving its hostname (or without,
// when CloudFront refuses); a reused one gets it beside the aliases it has.
func TestWebPreviewDistributionAlias(t *testing.T) {
	target := webPreviewTarget{previewID: "p1", loadBalancerDNS: "alb-x.elb.amazonaws.com", alias: testAlias}
	t.Run("created", func(t *testing.T) {
		cf := &fakeWebCloudFront{}
		deps := webDeps(t, &fakeWebStore{}, cf, nil)
		d, err := ensureWebPreviewDistribution(context.Background(), deps, target, io.Discard)
		if err != nil || !d.aliased || len(cf.creates) != 1 || aliasOf(cf.creates[0].DistributionConfig) != "1:"+testHostname {
			t.Fatalf("d %+v, err %v, creates %d", d, err, len(cf.creates))
		}
		checkViewerCertificate(t, "created", cf.creates[0].DistributionConfig)
	})
	t.Run("CNAMEAlreadyExists", func(t *testing.T) {
		cf := &fakeWebCloudFront{createErrs: []error{&cloudfrontTypes.CNAMEAlreadyExists{Message: aws.String("taken")}}}
		deps := webDeps(t, &fakeWebStore{}, cf, nil)
		d, err := ensureWebPreviewDistribution(context.Background(), deps, target, io.Discard)
		var taken *cloudfrontTypes.CNAMEAlreadyExists
		if err != nil || d.aliased || !errors.As(d.aliasErr, &taken) || d.domain != "d123.cloudfront.net" || len(cf.creates) != 2 || cf.creates[1].DistributionConfig.Aliases != nil {
			t.Errorf("d %+v, err %v, creates %d", d, err, len(cf.creates))
		}
	})
	t.Run("reused", func(t *testing.T) {
		cf := &fakeWebCloudFront{config: &cloudfrontTypes.DistributionConfig{Aliases: &cloudfrontTypes.Aliases{Quantity: aws.Int32(1), Items: []string{"old.example.com"}}}}
		deps := webDeps(t, &fakeWebStore{}, cf, nil)
		reused := target
		reused.existing = PreviewState{CloudFrontDistributionID: "E9", CloudFrontDomainName: "d9.cloudfront.net"}
		d, err := ensureWebPreviewDistribution(context.Background(), deps, reused, io.Discard)
		if err != nil || !d.aliased || d.domain != "d9.cloudfront.net" || len(cf.updates) != 1 || len(cf.creates) != 0 {
			t.Fatalf("d %+v, err %v, updates %d", d, err, len(cf.updates))
		}
		u := cf.updates[0]
		if aws.ToString(u.Id) != "E9" || aws.ToString(u.IfMatch) != "etag-E9" || aliasOf(u.DistributionConfig) != "2:old.example.com,"+testHostname {
			t.Errorf("update = %s %s %s", aws.ToString(u.Id), aws.ToString(u.IfMatch), aliasOf(u.DistributionConfig))
		}
		checkViewerCertificate(t, "reused", u.DistributionConfig)

		// Already serving it: no update.
		cf.updates = nil
		if d, err := ensureWebPreviewDistribution(context.Background(), deps, reused, io.Discard); err != nil || !d.aliased || len(cf.updates) != 0 {
			t.Errorf("again: d %+v, err %v, updates %d", d, err, len(cf.updates))
		}
		// Refused: logged, the distribution kept as it is.
		cf.config, cf.updateErr = &cloudfrontTypes.DistributionConfig{}, &cloudfrontTypes.CNAMEAlreadyExists{Message: aws.String("taken")}
		var logs syncBuffer
		var taken *cloudfrontTypes.CNAMEAlreadyExists
		if d, err := ensureWebPreviewDistribution(context.Background(), deps, reused, &logs); err != nil || d.aliased || !errors.As(d.aliasErr, &taken) || d.domain != "d9.cloudfront.net" {
			t.Errorf("refused: d %+v, err %v", d, err)
		}
		if !strings.Contains(logs.String(), "it keeps its cloudfront.net domain") {
			t.Errorf("logs = %q", logs.String())
		}
	})
}

// The backend tool's preview is served at its hostname once it answers, at
// its cloudfront.net URL otherwise; the verify tools accept both hosts.
// Without a hostname on record nothing is asked of IAM, ACM or
// deployment-server.
func TestWebServicePreviewServedAtItsHostname(t *testing.T) {
	fastHostnameProbes(t, 20*time.Millisecond)
	const hostURL = "https://" + testHostname
	for _, tc := range []struct {
		name      string
		existing  PreviewState
		written   bool
		answer    int
		wantURL   string
		wantHosts string
		wantCalls string
	}{
		{name: "answers", existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}, written: true,
			wantURL: hostURL, wantHosts: "d123.cloudfront.net," + testHostname, wantCalls: "grant,list,report hostname,probe"},
		{name: "not written", existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain},
			wantURL: "https://d123.cloudfront.net", wantHosts: "d123.cloudfront.net", wantCalls: "grant,list,report hostname"},
		{name: "never answers: falls back", existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}, written: true, answer: -1,
			wantURL: "https://d123.cloudfront.net", wantHosts: "d123.cloudfront.net"},
		{name: "no hostname", existing: PreviewState{CertificateDomain: testCertDomain},
			wantURL: "https://d123.cloudfront.net", wantHosts: "d123.cloudfront.net", wantCalls: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := issuedFakes()
			f.written, f.answerAfter = tc.written, tc.answer
			cf := &fakeWebCloudFront{}
			deps := webDeps(t, &fakeWebStore{existing: tc.existing}, cf, func(context.Context, WebServicePreviewDeployInput) (WebServicePreviewDeployOutput, error) {
				return WebServicePreviewDeployOutput{LoadBalancerDNS: "alb-x.elb.amazonaws.com"}, nil
			})
			deps.Hostnames = f.hostnames(io.Discard)
			d, err := DeployWebServicePreview(context.Background(), deps, "1-acme/api")
			if err != nil {
				t.Fatal(err)
			}
			if d.URL != tc.wantURL || d.HealthURL != tc.wantURL+"/healthz" {
				t.Errorf("URL %s, health %s; want %s", d.URL, d.HealthURL, tc.wantURL)
			}
			if hosts := strings.Join(deps.Record.Hosts(), ","); hosts != tc.wantHosts {
				t.Errorf("record hosts = %s, want %s", hosts, tc.wantHosts)
			}
			if got := strings.Join(f.callList(), ","); tc.wantCalls != "" || tc.existing.Hostname == "" {
				if got != tc.wantCalls {
					t.Errorf("calls = %s, want %s", got, tc.wantCalls)
				}
			}
			if aliased := cf.creates[0].DistributionConfig.Aliases != nil; aliased != (tc.existing.Hostname != "") {
				t.Errorf("distribution aliased = %v", aliased)
			}
		})
	}
}

// The agent's own static-site preview is served at its hostname once it
// answers (deployPreviewDirectory), with both hosts recorded.
func TestStaticSitePreviewServedAtItsHostname(t *testing.T) {
	cloud := installFakeStaticCloud(t)
	deployStaticPreview = func(in StaticPreviewDeployInput, _ io.Writer) (StaticPreviewDeployResult, error) {
		cloud.deploys = append(cloud.deploys, in)
		return StaticPreviewDeployResult{DistributionID: "E2", DomainName: "d2.cloudfront.net", Aliased: in.Alias != nil,
			UploadedKeys: []string{"assets/app.js", "index.html"}}, nil
	}
	f := issuedFakes()
	store := &fakeWebStore{existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}}
	var builds [][]string
	deps := stackSiteDeps(t, store, task_previews.StaticSiteBuildSettingsReplyV1{}, &builds)
	deps.Record = NewPreviewRecord(nil, io.Discard)
	deps.Hostnames = f.hostnames(io.Discard)
	out, err := deployPreviewDirectory(context.Background(), deps, "web", t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	if out.URL != "https://"+testHostname || !reflect.DeepEqual(cloud.deploys[0].Alias, testAlias) {
		t.Errorf("URL %s, alias %+v", out.URL, cloud.deploys[0].Alias)
	}
	if hosts := strings.Join(deps.Record.Hosts(), ","); hosts != "d2.cloudfront.net,"+testHostname {
		t.Errorf("record hosts = %s", hosts)
	}
	if want := []string{"64f0c0ffee0123456789abcd|" + testHostname + "|d2.cloudfront.net"}; !reflect.DeepEqual(f.hostReports, want) {
		t.Errorf("reports = %v", f.hostReports)
	}
	// The fresh distribution's probe guards the hostname URL the tool returned
	// too, and serving it under either name satisfies both.
	probe, token := deps.Record.pendingProbe(testHostname)
	if probe != "assets/app.js" {
		t.Fatalf("hostname probe = %q, want assets/app.js", probe)
	}
	deps.Record.probeServed(testHostname, token)
	if got, _ := deps.Record.pendingProbe("d2.cloudfront.net"); got != "" {
		t.Errorf("cloudfront probe still pending: %q", got)
	}
}

// In a stack round, a preview the plan wired at its hostname whose
// distribution CloudFront refuses it (a site's reservation or deploy, a
// backend's new or reused distribution) has that refusal as its activation's
// result; one the plan didn't wire records nothing.
func TestPreviewHostnamePlanRefusedAlias(t *testing.T) {
	const previewID = "64f0c0ffee0123456789abcd"
	taken := &cloudfrontTypes.CNAMEAlreadyExists{Message: aws.String("taken")}
	siteDeps := func(t *testing.T) (DeployStaticSitePreviewDeps, StaticSitePreviewPlan) {
		store := &fakeWebStore{existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}}
		var builds [][]string
		deps := stackSiteDeps(t, store, task_previews.StaticSiteBuildSettingsReplyV1{}, &builds)
		deps.Record = NewPreviewRecord(nil, io.Discard)
		plan, err := PlanStaticSitePreview(deps, "0-acme/web")
		if err != nil {
			t.Fatal(err)
		}
		return deps, plan
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, hostnames *PreviewHostnames, plan *PreviewHostnamePlan) error
	}{
		{name: "site reserved", run: func(t *testing.T, hostnames *PreviewHostnames, plan *PreviewHostnamePlan) error {
			cloud := installFakeStaticCloud(t)
			reservePreviewDist = func(in StaticPreviewDeployInput, _ io.Writer) (StaticPreviewDeployResult, error) {
				cloud.reserves = append(cloud.reserves, in)
				return StaticPreviewDeployResult{DistributionID: "E1", DomainName: "d1.cloudfront.net", AliasErr: taken}, nil
			}
			deps, p := siteDeps(t)
			deps.Hostnames, deps.HostnamePlan = hostnames, plan
			_, err := ReserveStaticSitePreview(context.Background(), deps, p)
			return err
		}},
		{name: "site deployed", run: func(t *testing.T, hostnames *PreviewHostnames, plan *PreviewHostnamePlan) error {
			cloud := installFakeStaticCloud(t)
			deployStaticPreview = func(in StaticPreviewDeployInput, _ io.Writer) (StaticPreviewDeployResult, error) {
				cloud.deploys = append(cloud.deploys, in)
				return StaticPreviewDeployResult{DistributionID: "E2", DomainName: "d2.cloudfront.net", AliasErr: taken, UploadedKeys: []string{"index.html"}}, nil
			}
			deps, p := siteDeps(t)
			deps.Hostnames, deps.HostnamePlan = hostnames, plan
			_, err := DeployStaticSitePreviewWith(context.Background(), deps, p, nil)
			return err
		}},
		{name: "backend created", run: func(t *testing.T, hostnames *PreviewHostnames, plan *PreviewHostnamePlan) error {
			cf := &fakeWebCloudFront{createErrs: []error{taken}}
			deps := webDeps(t, &fakeWebStore{existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}}, cf,
				func(context.Context, WebServicePreviewDeployInput) (WebServicePreviewDeployOutput, error) {
					return WebServicePreviewDeployOutput{LoadBalancerDNS: "alb-x.elb.amazonaws.com"}, nil
				})
			deps.Hostnames, deps.HostnamePlan = hostnames, plan
			_, err := DeployWebServicePreview(context.Background(), deps, "1-acme/api")
			return err
		}},
		{name: "backend reused", run: func(t *testing.T, hostnames *PreviewHostnames, plan *PreviewHostnamePlan) error {
			cf := &fakeWebCloudFront{config: &cloudfrontTypes.DistributionConfig{}, updateErr: taken}
			existing := PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain, CloudFrontDistributionID: "E9", CloudFrontDomainName: "d9.cloudfront.net"}
			deps := webDeps(t, &fakeWebStore{existing: existing}, cf,
				func(context.Context, WebServicePreviewDeployInput) (WebServicePreviewDeployOutput, error) {
					return WebServicePreviewDeployOutput{LoadBalancerDNS: "alb-x.elb.amazonaws.com"}, nil
				})
			deps.Hostnames, deps.HostnamePlan = hostnames, plan
			_, err := DeployWebServicePreview(context.Background(), deps, "1-acme/api")
			return err
		}},
	} {
		for _, wired := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, wired %v", tc.name, wired), func(t *testing.T) {
				f := issuedFakes()
				hostnames := f.hostnames(io.Discard)
				plan := NewPreviewHostnamePlan(context.Background(), hostnames)
				if wired {
					plan.Decide(previewID, testAlias)
				}
				if err := tc.run(t, hostnames, plan); err != nil {
					t.Fatal(err)
				}
				hostname, res, ok := plan.Wait(previewID)
				if !wired {
					if ok {
						t.Errorf("unwired: recorded %s %+v", hostname, res)
					}
					return
				}
				var cname *cloudfrontTypes.CNAMEAlreadyExists
				if !ok || hostname != testHostname || res.Answered || res.Written || !errors.Is(res.Err, ErrAliasRefused) || !errors.As(res.Err, &cname) {
					t.Errorf("ok %v, hostname %s, result %+v", ok, hostname, res)
				}
				if len(f.hostReports) != 0 {
					t.Errorf("reported %v for a refused alias", f.hostReports)
				}
			})
		}
	}
}

// The tool's publish_dir deploy doesn't wait for its hostname: the call
// returns the cloudfront.net URL at once while the activation runs in the
// background until the agent run ends, records both hosts once the hostname
// answers, and a later deploy then returns https://<hostname>.
func TestAgentBuiltStaticPreviewActivatesInTheBackground(t *testing.T) {
	cloud := installFakeStaticCloud(t)
	deployStaticPreview = func(in StaticPreviewDeployInput, _ io.Writer) (StaticPreviewDeployResult, error) {
		cloud.deploys = append(cloud.deploys, in)
		return StaticPreviewDeployResult{DistributionID: "E2", DomainName: "d2.cloudfront.net", Aliased: in.Alias != nil,
			UploadedKeys: []string{"assets/app.js", "index.html"}}, nil
	}
	f := issuedFakes()
	store := &fakeWebStore{existing: PreviewState{Hostname: testHostname, CertificateDomain: testCertDomain}}
	var builds [][]string
	deps := stackSiteDeps(t, store, task_previews.StaticSiteBuildSettingsReplyV1{}, &builds)
	writeTree(t, filepath.Join(deps.WorkDirHost, "0-acme", "web", "dist"), map[string]string{"index.html": "<h1>web</h1>"})
	deps.Record = NewPreviewRecord(nil, io.Discard)
	deps.Hostnames = f.hostnames(io.Discard)
	release, probing := make(chan struct{}), make(chan struct{}, 1)
	deps.Hostnames.Answers = func(ctx context.Context, _ string) error {
		select {
		case probing <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	tool := newPreviewBuilds()
	defer tool.stop()
	call := func() deployStaticSitePreviewResult {
		t.Helper()
		done := make(chan string, 1)
		go func() {
			out, err := handleDeployStaticSitePreview(context.Background(), deps, tool, json.RawMessage(`{"publish_dir":"0-acme/web/dist"}`))
			if err != nil {
				t.Error(err)
			}
			done <- out
		}()
		select {
		case out := <-done:
			var res deployStaticSitePreviewResult
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatalf("%s: %v", out, err)
			}
			return res
		case <-time.After(5 * time.Second):
			t.Fatal("the tool call waited for the hostname")
			return deployStaticSitePreviewResult{}
		}
	}
	if got := call(); got.URL != "https://d2.cloudfront.net" {
		t.Fatalf("first call URL = %s, want the cloudfront.net URL", got.URL)
	}
	<-probing
	if hosts := strings.Join(deps.Record.Hosts(), ","); hosts != "d2.cloudfront.net" {
		t.Errorf("record hosts before the hostname answered = %s", hosts)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for strings.Join(deps.Record.Hosts(), ",") != "d2.cloudfront.net,"+testHostname {
		if time.Now().After(deadline) {
			t.Fatalf("record hosts = %v, want both once the hostname answered", deps.Record.Hosts())
		}
		time.Sleep(time.Millisecond)
	}
	if got := call(); got.URL != "https://"+testHostname {
		t.Errorf("later call URL = %s, want the hostname", got.URL)
	}
	if len(f.hostReports) != 1 {
		t.Errorf("hostname reports = %v, want one", f.hostReports)
	}
	if probe, _ := deps.Record.pendingProbe(testHostname); probe != "assets/app.js" {
		t.Errorf("hostname probe = %q, want the distribution's", probe)
	}
}

// Every EnsurePreview names the production deployment the preview is built
// like: a QA stack site's and a backend's, never the agent's own static site,
// a detected site or the preview database.
func TestEnsurePreviewProductionServiceName(t *testing.T) {
	installFakeStaticCloud(t)
	ctx := context.Background()
	siteCase := func(t *testing.T, detected bool, run func(deps DeployStaticSitePreviewDeps, plan StaticSitePreviewPlan) error) []string {
		store := &fakeWebStore{}
		var builds [][]string
		deps := stackSiteDeps(t, store, task_previews.StaticSiteBuildSettingsReplyV1{}, &builds)
		deps.Record = NewPreviewRecord(nil, io.Discard)
		if detected {
			deps.BuildSettings = func(string) (task_previews.StaticSiteBuildSettingsReplyV1, error) {
				return task_previews.StaticSiteBuildSettingsReplyV1{}, nil
			}
			deps.DetectSite = func(string) (DetectedSite, string, bool) {
				return DetectedSite{Framework: "Vite", BuildCommand: "npm run build", PublishDirectory: "dist"}, "", true
			}
		}
		plan, err := PlanStaticSitePreview(deps, "0-acme/web")
		if err != nil {
			t.Fatal(err)
		}
		if err := run(deps, plan); err != nil {
			t.Fatal(err)
		}
		return store.production
	}
	for _, tc := range []struct {
		name     string
		detected bool
		run      func(deps DeployStaticSitePreviewDeps, plan StaticSitePreviewPlan) error
		want     string
	}{
		{name: "QA site reserved", run: func(deps DeployStaticSitePreviewDeps, plan StaticSitePreviewPlan) error {
			_, err := ReserveStaticSitePreview(ctx, deps, plan)
			return err
		}, want: "web"},
		{name: "QA site deployed", run: func(deps DeployStaticSitePreviewDeps, plan StaticSitePreviewPlan) error {
			_, err := DeployStaticSitePreviewWith(ctx, deps, plan, nil)
			return err
		}, want: "web"},
		{name: "QA site ensured", run: func(deps DeployStaticSitePreviewDeps, plan StaticSitePreviewPlan) error {
			_, _, err := EnsureStaticSitePreview(ctx, deps, plan)
			return err
		}, want: "web"},
		{name: "detected QA site", detected: true, run: func(deps DeployStaticSitePreviewDeps, plan StaticSitePreviewPlan) error {
			_, err := DeployStaticSitePreviewWith(ctx, deps, plan, nil)
			return err
		}, want: ""},
		{name: "the agent's own static site", run: func(deps DeployStaticSitePreviewDeps, plan StaticSitePreviewPlan) error {
			_, err := runRunnerBuiltPreview(ctx, deps, plan.plan)
			return err
		}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := siteCase(t, tc.detected, tc.run)
			if len(got) == 0 {
				t.Fatal("no EnsurePreview")
			}
			for _, name := range got {
				if name != tc.want {
					t.Errorf("production service names = %q, want %q", got, tc.want)
				}
			}
		})
	}
	t.Run("backend and its database", func(t *testing.T) {
		store, databases := &fakeWebStore{}, &fakeWebStore{}
		deps := webDeps(t, store, &fakeWebCloudFront{}, func(context.Context, WebServicePreviewDeployInput) (WebServicePreviewDeployOutput, error) {
			return WebServicePreviewDeployOutput{LoadBalancerDNS: "alb-x.elb.amazonaws.com"}, nil
		})
		deps.DatabaseStore = databases
		service := webService("api", "us-east-1", "services/api")
		service.PreviewDatabase = &task_previews.PreviewDatabaseV1{Mode: task_previews.PreviewDatabaseModeUse, Engine: "postgres", Version: "16", Variables: []string{"DATABASE_URL"}}
		deps.Settings = func(string) (task_previews.WebServicePreviewSettingsReplyV1, error) { return readyReply(service), nil }
		plan, err := PlanWebServicePreview(deps, "1-acme/api")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := EnsureWebServicePreview(ctx, deps, plan); err != nil {
			t.Fatal(err)
		}
		builds := newPreviewBuildsPending("deploying", webPreviewDeployingMessage)
		defer builds.stop()
		if _, err := handleDeployWebServicePreview(ctx, deps, builds, json.RawMessage(`{"repository":"1-acme/api"}`)); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(store.production, []string{"api", "api"}) || !reflect.DeepEqual(databases.production, []string{""}) {
			t.Errorf("backend %q, database %q", store.production, databases.production)
		}
	})
}

var waitingLine = regexp.MustCompile(`Preview hostnames: https://` + regexp.QuoteMeta(testHostname) +
	` isn't answering yet after (\d+) minutes \(last try: lookup failed on try (\d+)\); waiting up to 25 minutes\n`)

// A hostname still not answering is logged every step with its latest
// probe's error, and gives up naming that error, on one line, cut to 200
// bytes; one that answers sooner, or whose context ends, logs no such line.
func TestPreviewHostnameWait(t *testing.T) {
	t.Run("answers on the third probe", func(t *testing.T) {
		fastHostnameProbes(t, time.Second)
		hostnameWaitLogStep(t, 500*time.Millisecond)
		f := &fakeHostnames{written: true, answerAfter: 2}
		var logs syncBuffer
		if got := f.hostnames(&logs).Activate(context.Background(), "p1", testHostname, "d1.cloudfront.net"); !got.Answered || got.Err != nil {
			t.Errorf("result = %+v", got)
		}
		if f.probes != 3 || strings.Contains(logs.String(), "isn't answering yet") {
			t.Errorf("probes = %d, log = %q", f.probes, logs.String())
		}
	})

	t.Run("never answers", func(t *testing.T) {
		fastHostnameProbes(t, 90*time.Millisecond)
		hostnameWaitLogStep(t, 20*time.Millisecond)
		f := &fakeHostnames{written: true, answerAfter: -1,
			probeErr: func(n int) error { return fmt.Errorf("lookup failed on try %d", n) }}
		var logs syncBuffer
		got := f.hostnames(&logs).Activate(context.Background(), "p1", testHostname, "d1.cloudfront.net")
		f.mu.Lock()
		probes := f.probes
		f.mu.Unlock()
		want := fmt.Sprintf("https://%s did not answer within 25 minutes (last try: lookup failed on try %d)", testHostname, probes)
		if !got.Written || got.Answered || got.Err == nil || got.Err.Error() != want {
			t.Fatalf("result = %+v, want error %q", got, want)
		}
		if !strings.Contains(logs.String(), "Preview hostnames: "+want+"\n") {
			t.Errorf("log = %q", logs.String())
		}
		lines := waitingLine.FindAllStringSubmatch(logs.String(), -1)
		if len(lines) == 0 || len(lines) > 4 || strings.Count(logs.String(), "isn't answering yet") != len(lines) {
			t.Fatalf("waiting lines = %q in log %q", lines, logs.String())
		}
		lastTry := 0
		for i, line := range lines {
			minutes, _ := strconv.Atoi(line[1])
			try, _ := strconv.Atoi(line[2])
			if minutes != 5*(i+1) || try <= lastTry || try >= probes {
				t.Errorf("line %d = %q (tries %d)", i, line[0], probes)
			}
			lastTry = try
		}
	})

	t.Run("an error over lines and 200 bytes", func(t *testing.T) {
		fastHostnameProbes(t, 10*time.Millisecond)
		hostnameWaitLogStep(t, time.Hour)
		long := "Get \"https://" + testHostname + "\":\r\nremote error:\ntls: " + strings.Repeat("é", 150)
		f := &fakeHostnames{written: true, answerAfter: -1, probeErr: func(int) error { return errors.New(long) }}
		got := f.hostnames(io.Discard).Activate(context.Background(), "p1", testHostname, "d1.cloudfront.net")
		if got.Err == nil {
			t.Fatal("no error")
		}
		const prefix, suffix = "did not answer within 25 minutes (last try: ", ")"
		msg := got.Err.Error()
		i := strings.Index(msg, prefix)
		if i < 0 || !strings.HasSuffix(msg, suffix) {
			t.Fatalf("error = %q", msg)
		}
		last := strings.TrimSuffix(msg[i+len(prefix):], suffix)
		oneLine := strings.NewReplacer("\r\n", " ", "\n", " ").Replace(long)
		if len(last) > 200 || len(last) < 199 || !strings.HasPrefix(oneLine, last) || !utf8.ValidString(last) || strings.ContainsAny(last, "\r\n") {
			t.Errorf("last try = %q (%d bytes)", last, len(last))
		}
	})

	t.Run("context cancelled mid-wait", func(t *testing.T) {
		fastHostnameProbes(t, time.Minute)
		hostnameWaitLogStep(t, time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := &fakeHostnames{written: true, answerAfter: -1, probeErr: func(n int) error {
			if n == 3 {
				cancel()
			}
			return errors.New("no such host")
		}}
		var logs syncBuffer
		got := f.hostnames(&logs).Activate(ctx, "p1", testHostname, "d1.cloudfront.net")
		if !got.Written || got.Answered || !errors.Is(got.Err, context.Canceled) {
			t.Errorf("result = %+v", got)
		}
		if f.probes != 3 || strings.Contains(logs.String(), "did not answer") || strings.Contains(logs.String(), "isn't answering yet") {
			t.Errorf("probes = %d, log = %q", f.probes, logs.String())
		}
	})
}

const (
	testRecordName  = "_3f1a.x7f2q9.deploymentpreview.com."
	testRecordValue = "_9b2c.acm-validations.aws."
)

// pendingFakes are fakes with no certificate for testCertDomain, so one is
// requested; its describe hides the validation record noRecord times.
func pendingFakes(noRecord int) *fakeHostnames {
	return &fakeHostnames{requestArn: "arn:new", noRecord: noRecord,
		details: map[string]*acmTypes.CertificateDetail{"arn:new": pendingDetail(true)}}
}

func shortenRecordPoll(t *testing.T, interval time.Duration) {
	t.Helper()
	saved := PreviewValidationRecordPollInterval
	t.Cleanup(func() { PreviewValidationRecordPollInterval = saved })
	PreviewValidationRecordPollInterval = interval
}

func noRecordLine(domain string) string {
	return "Preview hostnames: ACM hasn't shown the DNS validation record of the certificate for " + domain + " yet, so it wasn't reported; it is reported the next time the certificate is checked\n"
}

func TestIssuedCertificateWaitStopsOnCancel(t *testing.T) {
	shortenRecordPoll(t, 20*time.Millisecond)
	f := pendingFakes(1 << 30)
	var logs strings.Builder
	h := f.hostnames(&logs)
	h.ValidationRecordWait = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	started := time.Now()
	if arn := h.IssuedCertificate(ctx, testCertDomain); arn != "" {
		t.Errorf("arn = %q", arn)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("took %v after the cancel, want it prompt", took)
	}
	if len(f.certReports) != 0 {
		t.Errorf("reports = %v, want none", f.certReports)
	}
}

func TestIssuedCertificateReportOutcomes(t *testing.T) {
	cases := []struct {
		name     string
		written  bool
		err      error
		wantLine string
		nilRep   bool
	}{
		{"written", true, nil, "Preview hostnames: deployment-server wrote the DNS validation record of the certificate for " + testCertDomain + "\n", false},
		{"not written", false, nil, "Preview hostnames: deployment-server didn't write the validation record of the certificate for " + testCertDomain + "\n", false},
		{"error", false, errors.New("unavailable"), "Preview hostnames: could not report the validation record of the certificate for " + testCertDomain + " (unavailable)\n", false},
		{"no reporter", false, nil, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := pendingFakes(0)
			var logs strings.Builder
			h := f.hostnames(&logs)
			h.GrantACM = nil
			h.ReportCertificate = func(domain, name, value string) (bool, error) {
				if name != testRecordName || value != testRecordValue {
					t.Errorf("reported %q %q", name, value)
				}
				return c.written, c.err
			}
			if c.nilRep {
				h.ReportCertificate = nil
			}
			h.IssuedCertificate(context.Background(), testCertDomain)
			out := logs.String()
			pending := "isn't issued yet (PENDING_VALIDATION)"
			if c.wantLine != "" {
				i := strings.Index(out, c.wantLine)
				if i < 0 || i > strings.Index(out, pending) {
					t.Errorf("logs = %q, want %q before the pending line", out, c.wantLine)
				}
			} else if strings.Count(out, "\n") != 1 || !strings.Contains(out, pending) {
				t.Errorf("logs = %q, want only the pending line", out)
			}
			if strings.Contains(out, "acm-validations") || strings.Contains(out, testRecordName) {
				t.Errorf("the log carries the validation record: %s", out)
			}
		})
	}
}

func TestIssuedCertificateNoRecordWithoutWait(t *testing.T) {
	shortenRecordPoll(t, time.Hour)
	f := pendingFakes(1 << 30)
	var logs strings.Builder
	h := f.hostnames(&logs)
	h.GrantACM = nil
	h.IssuedCertificate(context.Background(), testCertDomain)
	if f.describes != 1 || len(f.certReports) != 0 {
		t.Errorf("describes = %d, reports = %v; want 1 and none", f.describes, f.certReports)
	}
	if out := logs.String(); !strings.HasPrefix(out, noRecordLine(testCertDomain)) {
		t.Errorf("logs = %q, want them to start with %q", out, noRecordLine(testCertDomain))
	}
}

func TestIssuedCertificateNotPendingLogsNoRecordWait(t *testing.T) {
	for _, status := range []acmTypes.CertificateStatus{acmTypes.CertificateStatusFailed, acmTypes.CertificateStatusValidationTimedOut, ""} {
		t.Run(previewCertificateStatusText(status), func(t *testing.T) {
			f := &fakeHostnames{requestArn: "arn:dead", details: map[string]*acmTypes.CertificateDetail{"arn:dead": {Status: status}}}
			var logs strings.Builder
			h := f.hostnames(&logs)
			h.GrantACM = nil
			h.ValidationRecordWait = time.Hour
			if arn := h.IssuedCertificate(context.Background(), testCertDomain); arn != "" {
				t.Errorf("arn = %q", arn)
			}
			want := "Preview hostnames: the certificate for " + testCertDomain + " isn't issued yet (" + previewCertificateStatusText(status) + "); previews keep their cloudfront.net URLs\n"
			if out := logs.String(); out != want {
				t.Errorf("logs = %q, want only %q", out, want)
			}
			if f.describes != 1 || len(f.certReports) != 0 {
				t.Errorf("describes = %d, reports = %v; want 1 and none", f.describes, f.certReports)
			}
		})
	}
}

func TestDeleteDeadCertificates(t *testing.T) {
	timedOut, failed := acmTypes.CertificateStatusValidationTimedOut, acmTypes.CertificateStatusFailed
	f := &fakeHostnames{
		pages: [][]acmTypes.CertificateSummary{
			{
				summary("arn:timedout", testCertDomain, timedOut),
				summary("arn:keep", testCertDomain, timedOut),
				summary("arn:other", "*.other.deploymentpreview.com", timedOut),
				summary("arn:bare", "x7f2q9.deploymentpreview.com", failed),
			},
			{
				summary("arn:failed", testCertDomain, failed),
				summary("arn:inuse", testCertDomain, failed),
				summary("arn:nowissued", testCertDomain, timedOut),
				summary("arn:broken", testCertDomain, failed),
				summary("arn:after", testCertDomain, failed),
			},
		},
		details: map[string]*acmTypes.CertificateDetail{
			"arn:timedout":  {Status: timedOut},
			"arn:keep":      {Status: timedOut},
			"arn:other":     {Status: timedOut},
			"arn:bare":      {Status: failed},
			"arn:failed":    {Status: failed},
			"arn:inuse":     {Status: failed, InUseBy: []string{"arn:aws:cloudfront::1:distribution/E1"}},
			"arn:nowissued": {Status: acmTypes.CertificateStatusIssued},
			"arn:broken":    {Status: failed},
			"arn:after":     {Status: failed},
		},
		deleteErr: map[string]error{"arn:broken": errors.New("access denied")},
	}
	var logs strings.Builder
	f.hostnames(&logs).DeleteDeadCertificates(context.Background(), testCertDomain, "arn:keep")

	var tried []string
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "delete ") {
			tried = append(tried, strings.TrimPrefix(c, "delete "))
		}
	}
	if want := []string{"arn:timedout", "arn:failed", "arn:broken", "arn:after"}; !reflect.DeepEqual(tried, want) {
		t.Errorf("tried deleting %v, want %v", tried, want)
	}
	wantStatuses := []acmTypes.CertificateStatus{timedOut, failed}
	if len(f.listed) != 2 || !reflect.DeepEqual(f.listed[0], wantStatuses) || !reflect.DeepEqual(f.listed[1], wantStatuses) {
		t.Errorf("listed statuses = %v, want %v on both pages", f.listed, wantStatuses)
	}
	out := logs.String()
	for _, line := range []string{
		"Preview certificate for " + testCertDomain + ": deleted the earlier certificate arn:timedout (VALIDATION_TIMED_OUT)\n",
		"Preview certificate for " + testCertDomain + ": deleted the earlier certificate arn:failed (FAILED)\n",
		"Preview certificate for " + testCertDomain + ": could not delete the earlier certificate arn:broken (access denied)\n",
		"Preview certificate for " + testCertDomain + ": deleted the earlier certificate arn:after (FAILED)\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("logs = %q, want %q", out, line)
		}
	}
	if strings.Count(out, "\n") != 4 {
		t.Errorf("logs = %q, want 4 lines", out)
	}
}

func TestDeleteDeadCertificatesAtMostTen(t *testing.T) {
	f := &fakeHostnames{details: map[string]*acmTypes.CertificateDetail{}}
	var page []acmTypes.CertificateSummary
	for i := 0; i < 13; i++ {
		arn := fmt.Sprintf("arn:dead%d", i)
		page = append(page, summary(arn, testCertDomain, acmTypes.CertificateStatusFailed))
		f.details[arn] = &acmTypes.CertificateDetail{Status: acmTypes.CertificateStatusFailed}
	}
	f.pages = [][]acmTypes.CertificateSummary{page}
	f.hostnames(nil).DeleteDeadCertificates(context.Background(), testCertDomain, "arn:keep")
	deletes := 0
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "delete ") {
			deletes++
		}
	}
	if deletes != maxPreviewCertificateDeletes || maxPreviewCertificateDeletes != 10 {
		t.Errorf("deleted %d, want 10", deletes)
	}
}

func TestDeleteDeadCertificatesListFails(t *testing.T) {
	f := &fakeHostnames{listErr: errors.New("throttled")}
	var logs strings.Builder
	f.hostnames(&logs).DeleteDeadCertificates(context.Background(), testCertDomain, "arn:keep")
	if want := "Preview certificate for " + testCertDomain + ": could not list earlier certificates (throttled)\n"; logs.String() != want {
		t.Errorf("logs = %q, want %q", logs.String(), want)
	}
	if want := []string{"list"}; !reflect.DeepEqual(f.callList(), want) {
		t.Errorf("ACM calls = %v, want %v", f.callList(), want)
	}
}
