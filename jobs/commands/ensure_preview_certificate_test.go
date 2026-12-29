package commands

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmTypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"github.com/deployment-io/deployment-runner-kit/enums/commands_enums"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
)

const (
	ensureCertValidationName  = "_a1.x7f2q9.deploymentpreview.com."
	ensureCertValidationValue = "_b2.acm-validations.aws."
	ensureCertIssuedLine      = "Preview certificate for " + testPreviewDomain + ": issued\n"
	ensureCertWroteLine       = "Preview hostnames: deployment-server wrote the DNS validation record of the certificate for " + testPreviewDomain + "\n"
	ensureCertNoRecordLine    = "Preview hostnames: ACM hasn't shown the DNS validation record of the certificate for " + testPreviewDomain + " yet, so it wasn't reported; it is reported the next time the certificate is checked\n"
	ensureCertNotIssuedLine   = "Preview certificate for " + testPreviewDomain + ": not issued yet (see the lines above); it is issued once its DNS validation record is in place, usually within 30 minutes\n"
)

// ensureCertACM has the organization's preview certificate in status ("":
// none, so a request makes a PENDING_VALIDATION one), recording its calls.
// listErr fails ListCertificates. A PENDING_VALIDATION certificate's describe
// shows no validation record for its first noRecord calls; from describe
// number issuedAt (from 1; 0: never) on it is ISSUED; from describe number
// describeErrAt (0: never) on the describe fails. A list for the dead
// statuses is recorded as "list dead" and answers with no certificate.
type ensureCertACM struct {
	mu            sync.Mutex
	status        acmTypes.CertificateStatus
	listErr       error
	noRecord      int
	issuedAt      int
	describeErrAt int
	describes     int
	calls         []string
}

func (a *ensureCertACM) record(call string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, call)
}

func (a *ensureCertACM) callList() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string{}, a.calls...)
}

func (a *ensureCertACM) ListCertificates(_ context.Context, in *acm.ListCertificatesInput, _ ...func(*acm.Options)) (*acm.ListCertificatesOutput, error) {
	for _, s := range in.CertificateStatuses {
		if s == acmTypes.CertificateStatusValidationTimedOut {
			a.record("list dead")
			return &acm.ListCertificatesOutput{}, nil
		}
	}
	a.record("list")
	if a.listErr != nil {
		return nil, a.listErr
	}
	out := &acm.ListCertificatesOutput{}
	if a.status != "" {
		out.CertificateSummaryList = []acmTypes.CertificateSummary{{CertificateArn: aws.String("arn:cert"), DomainName: aws.String(testPreviewDomain), Status: a.status}}
	}
	return out, nil
}

func (a *ensureCertACM) RequestCertificate(context.Context, *acm.RequestCertificateInput, ...func(*acm.Options)) (*acm.RequestCertificateOutput, error) {
	a.record("request")
	return &acm.RequestCertificateOutput{CertificateArn: aws.String("arn:cert")}, nil
}

func (a *ensureCertACM) DescribeCertificate(context.Context, *acm.DescribeCertificateInput, ...func(*acm.Options)) (*acm.DescribeCertificateOutput, error) {
	a.record("describe")
	a.mu.Lock()
	a.describes++
	n := a.describes
	a.mu.Unlock()
	if a.describeErrAt > 0 && n >= a.describeErrAt {
		return nil, errors.New("throttled")
	}
	status := a.status
	if status == "" {
		status = acmTypes.CertificateStatusPendingValidation
	}
	if a.issuedAt > 0 && n >= a.issuedAt {
		status = acmTypes.CertificateStatusIssued
	}
	detail := &acmTypes.CertificateDetail{Status: status}
	if status == acmTypes.CertificateStatusPendingValidation && n > a.noRecord {
		detail.DomainValidationOptions = []acmTypes.DomainValidation{{ResourceRecord: &acmTypes.ResourceRecord{
			Name: aws.String(ensureCertValidationName), Value: aws.String(ensureCertValidationValue)}}}
	} else if status == acmTypes.CertificateStatusPendingValidation {
		detail.DomainValidationOptions = []acmTypes.DomainValidation{{DomainName: aws.String(testPreviewDomain)}}
	}
	return &acm.DescribeCertificateOutput{Certificate: detail}, nil
}

func (a *ensureCertACM) DeleteCertificate(_ context.Context, in *acm.DeleteCertificateInput, _ ...func(*acm.Options)) (*acm.DeleteCertificateOutput, error) {
	a.record("delete " + aws.ToString(in.CertificateArn))
	return &acm.DeleteCertificateOutput{}, nil
}

// ensureCertFixture replaces the grant, the ACM client and the report RPC of
// an EnsurePreviewCertificate Job.
type ensureCertFixture struct {
	acm       *ensureCertACM
	acmBuilt  int
	grants    int
	reports   []task_previews.ReportOrganizationPreviewCertificateArgsV1
	reportOrg []string
	timeouts  []time.Duration
}

func stubEnsurePreviewCertificate(t *testing.T, a *ensureCertACM) *ensureCertFixture {
	t.Helper()
	savedReport, savedGrant, savedACM := reportOrganizationPreviewCertificateRPC, grantPreviewACMAccess, buildPreviewACM
	savedTaskReport := reportPreviewCertificateRPC
	t.Cleanup(func() {
		reportOrganizationPreviewCertificateRPC, grantPreviewACMAccess, buildPreviewACM = savedReport, savedGrant, savedACM
		reportPreviewCertificateRPC = savedTaskReport
	})
	f := &ensureCertFixture{acm: a}
	reportOrganizationPreviewCertificateRPC = func(org string, args task_previews.ReportOrganizationPreviewCertificateArgsV1, timeout time.Duration) (bool, error) {
		f.reports, f.reportOrg, f.timeouts = append(f.reports, args), append(f.reportOrg, org), append(f.timeouts, timeout)
		return true, nil
	}
	reportPreviewCertificateRPC = func(string, task_previews.ReportPreviewCertificateArgsV1, time.Duration) (bool, error) {
		t.Error("the Task report RPC was called")
		return false, nil
	}
	grantPreviewACMAccess = func(map[string]interface{}) error {
		f.grants++
		return nil
	}
	buildPreviewACM = func(map[string]interface{}) (agenttools.PreviewACM, error) {
		f.acmBuilt++
		return a, nil
	}
	return f
}

func ensurePreviewCertificateParameters() map[string]interface{} {
	parameters := map[string]interface{}{}
	jobs.SetParameterValue(parameters, parameters_enums.OrganizationIDNamespace, "org-1")
	jobs.SetParameterValue(parameters, parameters_enums.JobID, "job-9")
	jobs.SetParameterValue(parameters, parameters_enums.PreviewCertificateDomain, testPreviewDomain)
	return parameters
}

func TestEnsurePreviewCertificateIssued(t *testing.T) {
	a := &ensureCertACM{status: acmTypes.CertificateStatusIssued}
	f := stubEnsurePreviewCertificate(t, a)
	var logs lockedBuffer
	if _, err := (&EnsurePreviewCertificate{}).Run(ensurePreviewCertificateParameters(), &logs); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if len(f.reports) != 0 {
		t.Errorf("reports = %+v, want none", f.reports)
	}
	if want := []string{"list", "list dead"}; !reflect.DeepEqual(a.calls, want) {
		t.Errorf("ACM calls = %v, want %v", a.calls, want)
	}
	if !strings.HasSuffix(logs.String(), ensureCertIssuedLine) {
		t.Errorf("logs = %q, want them to end with %q", logs.String(), ensureCertIssuedLine)
	}
}

func TestEnsurePreviewCertificateRequestsAndReports(t *testing.T) {
	cases := []struct {
		name      string
		status    acmTypes.CertificateStatus
		wantCalls []string
	}{
		{"none exists", "", []string{"list", "request", "describe"}},
		{"pending validation", acmTypes.CertificateStatusPendingValidation, []string{"list", "describe"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &ensureCertACM{status: c.status}
			f := stubEnsurePreviewCertificate(t, a)
			var logs lockedBuffer
			if _, err := (&EnsurePreviewCertificate{}).Run(ensurePreviewCertificateParameters(), &logs); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if !reflect.DeepEqual(a.calls, c.wantCalls) {
				t.Errorf("ACM calls = %v, want %v", a.calls, c.wantCalls)
			}
			if f.grants != 1 || f.acmBuilt != 1 {
				t.Errorf("grants = %d, ACM clients = %d; want 1, 1", f.grants, f.acmBuilt)
			}
			want := task_previews.ReportOrganizationPreviewCertificateArgsV1{JobID: "job-9", CertificateDomain: testPreviewDomain,
				ValidationName: ensureCertValidationName, ValidationValue: ensureCertValidationValue}
			if !reflect.DeepEqual(f.reports, []task_previews.ReportOrganizationPreviewCertificateArgsV1{want}) {
				t.Errorf("reports = %+v, want [%+v]", f.reports, want)
			}
			if !reflect.DeepEqual(f.reportOrg, []string{"org-1"}) || !reflect.DeepEqual(f.timeouts, []time.Duration{reportPreviewCertificateTimeout}) {
				t.Errorf("report organizations = %v, timeouts = %v", f.reportOrg, f.timeouts)
			}
			out := logs.String()
			if !strings.Contains(out, "isn't issued yet (PENDING_VALIDATION)") {
				t.Errorf("logs = %q, want the PENDING_VALIDATION line", out)
			}
			if !strings.HasSuffix(out, ensureCertNotIssuedLine) {
				t.Errorf("logs = %q, want them to end with %q", out, ensureCertNotIssuedLine)
			}
			if strings.Contains(out, "acm-validations") || strings.Contains(out, ensureCertValidationName) {
				t.Errorf("the log carries the validation record: %s", out)
			}
			if !strings.Contains(out, ensureCertWroteLine) {
				t.Errorf("logs = %q, want %q", out, ensureCertWroteLine)
			}
		})
	}
}

func TestEnsurePreviewCertificateACMFails(t *testing.T) {
	a := &ensureCertACM{listErr: errors.New("access denied")}
	f := stubEnsurePreviewCertificate(t, a)
	var logs lockedBuffer
	if _, err := (&EnsurePreviewCertificate{}).Run(ensurePreviewCertificateParameters(), &logs); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if len(f.reports) != 0 {
		t.Errorf("reports = %+v, want none", f.reports)
	}
	if calls := a.callList(); reflect.DeepEqual(calls, []string{"list"}) == false {
		t.Errorf("ACM calls = %v, want [list] (no dead certificates cleaned up)", calls)
	}
	out := logs.String()
	failure := "could not get the certificate for " + testPreviewDomain + " from ACM (list certificates: access denied)"
	i := strings.Index(out, failure)
	if i < 0 || !strings.HasSuffix(out, ensureCertNotIssuedLine) || i > strings.Index(out, ensureCertNotIssuedLine) {
		t.Errorf("logs = %q, want the ACM failure and then %q", out, ensureCertNotIssuedLine)
	}
}

// shortenRecordWait makes the Job wait at most wait for the validation
// record, describing again every interval.
func shortenRecordWait(t *testing.T, wait, interval time.Duration) {
	t.Helper()
	savedWait, savedInterval := previewCertificateRecordWait, agenttools.PreviewValidationRecordPollInterval
	t.Cleanup(func() {
		previewCertificateRecordWait, agenttools.PreviewValidationRecordPollInterval = savedWait, savedInterval
	})
	previewCertificateRecordWait, agenttools.PreviewValidationRecordPollInterval = wait, interval
}

func TestEnsurePreviewCertificateRecordWaitFitsTimeout(t *testing.T) {
	if ensurePreviewCertificateRecordWait != 2*time.Minute || ensurePreviewCertificateRecordWait+reportPreviewCertificateTimeout >= ensurePreviewCertificateTimeout {
		t.Errorf("wait %v + report %v doesn't fit in %v", ensurePreviewCertificateRecordWait, reportPreviewCertificateTimeout, ensurePreviewCertificateTimeout)
	}
}

// A new certificate's record is waited for: reported once it shows, not
// reported when the wait runs out, the status changes or a describe fails.
func TestEnsurePreviewCertificateRecordWait(t *testing.T) {
	never := 1 << 30
	recheckLine := "Preview hostnames: could not describe the certificate for " + testPreviewDomain + " again while waiting for its DNS validation record (throttled)\n"
	firstFailLine := "could not get the certificate for " + testPreviewDomain + " from ACM (describe certificate: throttled)"
	describes := func(n int) []string {
		calls := []string{"list", "request"}
		for i := 0; i < n; i++ {
			calls = append(calls, "describe")
		}
		return calls
	}
	cases := []struct {
		name       string
		acm        *ensureCertACM
		wait       time.Duration
		wantCalls  []string // nil: at least two describes, no cleanup
		wantReport bool
		wantLines  []string
		absent     []string
		wantSuffix string
	}{
		{name: "record on the 3rd describe", acm: &ensureCertACM{noRecord: 2}, wait: 5 * time.Second,
			wantCalls: describes(3), wantReport: true,
			wantLines: []string{ensureCertWroteLine}, absent: []string{ensureCertNoRecordLine}, wantSuffix: ensureCertNotIssuedLine},
		{name: "record never shown", acm: &ensureCertACM{noRecord: never}, wait: 200 * time.Millisecond,
			wantLines: []string{ensureCertNoRecordLine}, wantSuffix: ensureCertNotIssuedLine},
		{name: "issued during the wait", acm: &ensureCertACM{noRecord: never, issuedAt: 3}, wait: 5 * time.Second,
			wantCalls: append(describes(3), "list dead"), absent: []string{ensureCertNoRecordLine}, wantSuffix: ensureCertIssuedLine},
		{name: "later describe fails", acm: &ensureCertACM{noRecord: never, describeErrAt: 2}, wait: 5 * time.Second,
			wantCalls: describes(2), wantLines: []string{recheckLine, ensureCertNoRecordLine, "isn't issued yet (PENDING_VALIDATION)"},
			absent: []string{"could not get the certificate"}, wantSuffix: ensureCertNotIssuedLine},
		{name: "first describe fails", acm: &ensureCertACM{describeErrAt: 1}, wait: 5 * time.Second,
			wantCalls: describes(1), wantLines: []string{firstFailLine}, absent: []string{recheckLine}, wantSuffix: ensureCertNotIssuedLine},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			interval := 20 * time.Millisecond
			shortenRecordWait(t, c.wait, interval)
			f := stubEnsurePreviewCertificate(t, c.acm)
			var logs lockedBuffer
			started := time.Now()
			if _, err := (&EnsurePreviewCertificate{}).Run(ensurePreviewCertificateParameters(), &logs); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if took := time.Since(started); took > c.wait+interval+500*time.Millisecond {
				t.Errorf("the Job took %v, want at most %v plus slack", took, c.wait+interval)
			}
			calls := c.acm.callList()
			if c.wantCalls != nil && !reflect.DeepEqual(calls, c.wantCalls) {
				t.Errorf("ACM calls = %v, want %v", calls, c.wantCalls)
			}
			if c.wantCalls == nil && (c.acm.describes < 2 || calls[len(calls)-1] != "describe") {
				t.Errorf("ACM calls = %v, want describes during the wait and no cleanup", calls)
			}
			var wantReports []task_previews.ReportOrganizationPreviewCertificateArgsV1
			if c.wantReport {
				wantReports = append(wantReports, task_previews.ReportOrganizationPreviewCertificateArgsV1{JobID: "job-9", CertificateDomain: testPreviewDomain,
					ValidationName: ensureCertValidationName, ValidationValue: ensureCertValidationValue})
			}
			if !reflect.DeepEqual(f.reports, wantReports) {
				t.Errorf("reports = %+v, want %+v", f.reports, wantReports)
			}
			out := logs.String()
			for _, line := range c.wantLines {
				if !strings.Contains(out, line) {
					t.Errorf("logs = %q, want %q", out, line)
				}
			}
			for _, line := range c.absent {
				if strings.Contains(out, line) {
					t.Errorf("logs = %q, don't want %q", out, line)
				}
			}
			if !strings.HasSuffix(out, c.wantSuffix) {
				t.Errorf("logs = %q, want them to end with %q", out, c.wantSuffix)
			}
			if strings.Contains(out, "acm-validations") || strings.Contains(out, ensureCertValidationName) {
				t.Errorf("the log carries the validation record: %s", out)
			}
		})
	}
}

// A Task Job doesn't wait for the record: one describe, no sleep.
func TestTaskPreviewHostnamesDontWaitForRecord(t *testing.T) {
	shortenRecordWait(t, time.Hour, time.Hour)
	a := &ensureCertACM{noRecord: 1 << 30}
	savedCert, savedGrant, savedACM := reportPreviewCertificateRPC, grantPreviewACMAccess, buildPreviewACM
	t.Cleanup(func() {
		reportPreviewCertificateRPC, grantPreviewACMAccess, buildPreviewACM = savedCert, savedGrant, savedACM
	})
	reportPreviewCertificateRPC = func(string, task_previews.ReportPreviewCertificateArgsV1, time.Duration) (bool, error) {
		t.Error("the certificate was reported without a record")
		return false, nil
	}
	grantPreviewACMAccess = func(map[string]interface{}) error { return nil }
	buildPreviewACM = func(map[string]interface{}) (agenttools.PreviewACM, error) { return a, nil }
	parameters := map[string]interface{}{}
	jobs.SetParameterValue(parameters, parameters_enums.JobID, "job-9")
	var logs lockedBuffer
	h := newPreviewHostnames(commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: "task-1"}, parameters, &logs)
	if h.ValidationRecordWait != 0 {
		t.Fatalf("ValidationRecordWait = %v, want 0", h.ValidationRecordWait)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := time.Now()
	if arn := h.IssuedCertificate(ctx, testPreviewDomain); arn != "" {
		t.Errorf("arn = %q, want none", arn)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("took %v, want no wait", took)
	}
	if want := []string{"list", "request", "describe"}; !reflect.DeepEqual(a.callList(), want) {
		t.Errorf("ACM calls = %v, want %v", a.callList(), want)
	}
	if out := logs.String(); !strings.Contains(out, ensureCertNoRecordLine) {
		t.Errorf("logs = %q, want %q", out, ensureCertNoRecordLine)
	}
}

func TestEnsurePreviewCertificateMissingParameters(t *testing.T) {
	for _, missing := range []parameters_enums.Key{parameters_enums.OrganizationIDNamespace, parameters_enums.JobID, parameters_enums.PreviewCertificateDomain} {
		t.Run(missing.String(), func(t *testing.T) {
			a := &ensureCertACM{}
			f := stubEnsurePreviewCertificate(t, a)
			parameters := ensurePreviewCertificateParameters()
			key, err := missing.Key()
			if err != nil {
				t.Fatal(err)
			}
			delete(parameters, key)
			var logs lockedBuffer
			if _, err := (&EnsurePreviewCertificate{}).Run(parameters, &logs); err == nil {
				t.Fatal("err = nil, want the Job to fail")
			}
			if len(a.calls) != 0 || f.grants != 0 || f.acmBuilt != 0 || len(f.reports) != 0 {
				t.Errorf("ACM calls = %v, grants = %d, ACM clients = %d, reports = %d; want none",
					a.calls, f.grants, f.acmBuilt, len(f.reports))
			}
		})
	}
}

func TestGetEnsurePreviewCertificateCommand(t *testing.T) {
	cmd, err := Get(commands_enums.EnsurePreviewCertificate)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if _, ok := cmd.(*EnsurePreviewCertificate); !ok {
		t.Fatalf("command = %T, want *EnsurePreviewCertificate", cmd)
	}
}
