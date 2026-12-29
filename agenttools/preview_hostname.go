package agenttools

// preview_hostname.go serves a Task preview at the hostname deployment-server
// assigned it, https://<service>-<tag>.<org>.deploymentpreview.com, instead of
// its CloudFront domain. EnsurePreview's reply carries the hostname and the
// wildcard its certificate covers ("*.<org>.deploymentpreview.com"); with both,
// the runner:
//
//  1. makes sure ACM in us-east-1 (CloudFront's) has that certificate — finds
//     it, or requests it — and, while it awaits validation, reports its DNS
//     validation record to deployment-server, which writes it. It never waits
//     for the certificate to be issued;
//  2. once the certificate is ISSUED, gives the preview's distribution the
//     hostname as its alias, with the certificate;
//  3. reports the hostname and the distribution's domain to deployment-server,
//     which writes the hostname's DNS record and answers once it is live
//     (Written);
//  4. polls https://<hostname> until it answers over verified TLS, for at most
//     25 minutes (a new CloudFront distribution serves its alias only once it
//     has deployed to the edges), and then uses that URL.
//
// Anything that fails along the way is logged and the preview keeps its
// cloudfront.net URL — except in a stack round wired at its hostnames, whose
// peers were built against them: there the round fails the preview's deploy
// (PreviewHostnamePlan.Refuse and Wait carry why). Without a hostname or a certificate domain in the reply
// (an older deployment-server, or the feature off) nothing here runs.

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmTypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	cloudfrontTypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
)

// PreviewHostnameProbeInterval is how often a hostname is probed until it
// answers, PreviewHostnameAnswerLimit how long it is given, and
// PreviewHostnameWaitLogStep how often a hostname still not answering is
// logged meanwhile. Vars so tests can shorten them.
var (
	PreviewHostnameProbeInterval = 10 * time.Second
	PreviewHostnameAnswerLimit   = 25 * time.Minute
	PreviewHostnameWaitLogStep   = 5 * time.Minute
)

// previewHostnameProbeErrorMax bounds a probe's error as logged.
const previewHostnameProbeErrorMax = 200

// previewHostnameProbeTimeout bounds one probe request.
const previewHostnameProbeTimeout = 10 * time.Second

// PreviewACM is the part of the ACM client the preview certificate uses.
type PreviewACM interface {
	ListCertificates(ctx context.Context, params *acm.ListCertificatesInput, optFns ...func(*acm.Options)) (*acm.ListCertificatesOutput, error)
	RequestCertificate(ctx context.Context, params *acm.RequestCertificateInput, optFns ...func(*acm.Options)) (*acm.RequestCertificateOutput, error)
	DescribeCertificate(ctx context.Context, params *acm.DescribeCertificateInput, optFns ...func(*acm.Options)) (*acm.DescribeCertificateOutput, error)
	DeleteCertificate(ctx context.Context, params *acm.DeleteCertificateInput, optFns ...func(*acm.Options)) (*acm.DeleteCertificateOutput, error)
}

// PreviewValidationRecordPollInterval is how often a PENDING_VALIDATION
// certificate is described again while IssuedCertificate waits for ACM to
// show its validation record. A var so tests can shorten it.
var PreviewValidationRecordPollInterval = 5 * time.Second

// maxPreviewCertificateDeletes bounds the dead certificates one
// DeleteDeadCertificates call deletes; the rest wait for the next call.
const maxPreviewCertificateDeletes = 10

// PreviewHostnames is what serves a Job's previews at their hostnames, shared
// by its preview deploys. A nil *PreviewHostnames serves none.
type PreviewHostnames struct {
	// GrantACM grants this runner the ACM permissions, before its first ACM
	// call in the Job. An error is logged and the preview carries on.
	GrantACM func(ctx context.Context) error
	// ACM builds the ACM client of us-east-1.
	ACM func(ctx context.Context) (PreviewACM, error)
	// ReportCertificate is TaskPreviews.ReportPreviewCertificateV1: it reports
	// the certificate's DNS validation record and whether deployment-server
	// wrote it.
	ReportCertificate func(certificateDomain, validationName, validationValue string) (bool, error)
	// ReportHostname is TaskPreviews.ReportPreviewHostnameV1, within
	// ReportPreviewHostnameTimeout: whether deployment-server wrote the
	// hostname's DNS record and it is live.
	ReportHostname func(previewID, hostname, distributionDomain string) (bool, error)
	// Answers makes one request to url: nil once an HTTPS response arrived
	// over a verified certificate, whatever its status. Nil: answersHTTPS.
	Answers func(ctx context.Context, url string) error
	// Logs is the Job's log writer.
	Logs io.Writer
	// ValidationRecordWait is how long IssuedCertificate waits for ACM to show
	// the DNS validation record of a PENDING_VALIDATION certificate (ACM adds
	// it a few seconds after the request). Zero: no wait.
	ValidationRecordWait time.Duration

	mu      sync.Mutex
	granted bool
	// issued is, per certificate domain, its ISSUED certificate's ARN.
	issued map[string]string
	// answered is, per hostname that answered in this Job, the distribution
	// domain it answered for: a later deploy to it doesn't wait again.
	answered map[string]string
}

// ReportPreviewHostnameTimeout bounds one ReportPreviewHostnameV1 call. The
// call is silent while deployment-server waits (at most 4 minutes) for its
// record to go live, and the load balancer in front of it drops a connection
// idle for 350 seconds: both stay under that.
const ReportPreviewHostnameTimeout = 5 * time.Minute

// PreviewHostname is a preview served at its hostname with the certificate
// CertificateArn.
type PreviewHostname struct {
	Hostname       string
	CertificateArn string
}

func (h *PreviewHostnames) logf(format string, args ...interface{}) {
	if h.Logs != nil {
		io.WriteString(h.Logs, fmt.Sprintf(format, args...))
	}
}

// Choose is the hostname a preview outside a hostname-wired stack uses:
// existing's Hostname when it and CertificateDomain are set and that domain's
// certificate is ISSUED; else nil. With either empty, nothing is asked of IAM
// or ACM.
func (h *PreviewHostnames) Choose(ctx context.Context, existing PreviewState) *PreviewHostname {
	if h == nil || existing.Hostname == "" || existing.CertificateDomain == "" {
		return nil
	}
	arn := h.IssuedCertificate(ctx, existing.CertificateDomain)
	if arn == "" {
		return nil
	}
	return &PreviewHostname{Hostname: existing.Hostname, CertificateArn: arn}
}

// IssuedCertificate is the ARN of domain's certificate once ACM has issued
// it; "" while it hasn't, or when anything failed (logged). It finds the
// certificate or requests it, and reports its validation record while it
// awaits validation; it never waits for issuance.
func (h *PreviewHostnames) IssuedCertificate(ctx context.Context, domain string) string {
	if h == nil || domain == "" {
		return ""
	}
	h.mu.Lock()
	arn := h.issued[domain]
	h.mu.Unlock()
	if arn != "" {
		return arn
	}
	h.grantACM(ctx)
	if ctx.Err() != nil || h.ACM == nil {
		return ""
	}
	client, err := h.ACM(ctx)
	if err != nil {
		h.logf("Preview hostnames: could not build the ACM client (%s); previews keep their cloudfront.net URLs\n", err)
		return ""
	}
	cert, err := ensurePreviewCertificate(ctx, client, domain, h.ValidationRecordWait)
	if err != nil {
		h.logf("Preview hostnames: could not get the certificate for %s from ACM (%s); previews keep their cloudfront.net URLs\n", domain, err)
		return ""
	}
	if cert.status == acmTypes.CertificateStatusIssued {
		h.mu.Lock()
		if h.issued == nil {
			h.issued = map[string]string{}
		}
		h.issued[domain] = cert.arn
		h.mu.Unlock()
		return cert.arn
	}
	if cert.recheckErr != nil {
		h.logf("Preview hostnames: could not describe the certificate for %s again while waiting for its DNS validation record (%s)\n", domain, cert.recheckErr)
	}
	// Only a PENDING_VALIDATION certificate has a record to wait for: one that
	// FAILED or timed out never shows it.
	if cert.status == acmTypes.CertificateStatusPendingValidation {
		h.reportValidation(domain, cert.validation)
	}
	h.logf("Preview hostnames: the certificate for %s isn't issued yet (%s); previews keep their cloudfront.net URLs\n", domain, previewCertificateStatusText(cert.status))
	return ""
}

func previewCertificateStatusText(status acmTypes.CertificateStatus) string {
	if status == "" {
		return "status unknown"
	}
	return string(status)
}

// grantACM grants the ACM permissions once per Job, before its first ACM call.
func (h *PreviewHostnames) grantACM(ctx context.Context) {
	h.mu.Lock()
	done := h.granted
	h.granted = true
	h.mu.Unlock()
	if done || h.GrantACM == nil {
		return
	}
	if err := h.GrantACM(ctx); err != nil {
		h.logf("Preview hostnames: could not grant this runner the ACM permissions (%s); continuing\n", err)
	}
}

// previewCertificateRequest is the request for domain's certificate. Its
// idempotency token is the domain's: ACM makes one certificate of the requests
// with one token within an hour, so two Jobs requesting at once get one.
func previewCertificateRequest(domain string) *acm.RequestCertificateInput {
	sum := sha256.Sum256([]byte(domain))
	return &acm.RequestCertificateInput{
		DomainName:       aws.String(domain),
		ValidationMethod: acmTypes.ValidationMethodDns,
		KeyAlgorithm:     acmTypes.KeyAlgorithmRsa2048,
		Options: &acmTypes.CertificateOptions{
			CertificateTransparencyLoggingPreference: acmTypes.CertificateTransparencyLoggingPreferenceEnabled,
		},
		IdempotencyToken: aws.String(hex.EncodeToString(sum[:])[:32]),
	}
}

// previewCertificate is the preview certificate as ACM has it.
type previewCertificate struct {
	arn    string
	status acmTypes.CertificateStatus
	// validation is its DNS validation record while it is PENDING_VALIDATION
	// and ACM shows one; else nil.
	validation *acmTypes.ResourceRecord
	// recheckErr is the error of a describe after the first one, which ended
	// the wait for the validation record; else nil.
	recheckErr error
}

// ensurePreviewCertificate is domain's certificate: one for exactly domain
// that is ISSUED (preferred) or PENDING_VALIDATION, or else a new one
// requested. One that FAILED or timed out isn't counted. While it is
// PENDING_VALIDATION without a validation record, it is described again every
// PreviewValidationRecordPollInterval for at most wait (zero: not at all).
func ensurePreviewCertificate(ctx context.Context, client PreviewACM, domain string, wait time.Duration) (previewCertificate, error) {
	pending := ""
	var next *string
	for {
		out, err := client.ListCertificates(ctx, &acm.ListCertificatesInput{
			CertificateStatuses: []acmTypes.CertificateStatus{acmTypes.CertificateStatusIssued, acmTypes.CertificateStatusPendingValidation},
			NextToken:           next,
		})
		if err != nil {
			return previewCertificate{}, fmt.Errorf("list certificates: %w", err)
		}
		if out == nil {
			break
		}
		for _, c := range out.CertificateSummaryList {
			if aws.ToString(c.DomainName) != domain {
				continue
			}
			switch c.Status {
			case acmTypes.CertificateStatusIssued:
				return previewCertificate{arn: aws.ToString(c.CertificateArn), status: c.Status}, nil
			case acmTypes.CertificateStatusPendingValidation:
				if pending == "" {
					pending = aws.ToString(c.CertificateArn)
				}
			}
		}
		if aws.ToString(out.NextToken) == "" {
			break
		}
		next = out.NextToken
	}
	arn := pending
	if arn == "" {
		out, err := client.RequestCertificate(ctx, previewCertificateRequest(domain))
		if err != nil {
			return previewCertificate{}, fmt.Errorf("request certificate: %w", err)
		}
		arn = aws.ToString(out.CertificateArn)
		if arn == "" {
			return previewCertificate{}, errors.New("request certificate: no ARN in the reply")
		}
	}
	// A pending certificate may have been issued since; a requested one may be
	// the one an earlier request with the token made within the hour (even
	// FAILED); and only the description has the validation record.
	described, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{CertificateArn: aws.String(arn)})
	if err != nil {
		return previewCertificate{}, fmt.Errorf("describe certificate: %w", err)
	}
	cert := describedPreviewCertificate(arn, described)
	deadline := time.Now().Add(wait)
	for cert.status == acmTypes.CertificateStatusPendingValidation && cert.validation == nil && time.Now().Before(deadline) {
		timer := time.NewTimer(PreviewValidationRecordPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return cert, nil
		case <-timer.C:
		}
		described, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{CertificateArn: aws.String(arn)})
		if err != nil {
			// The certificate as the last successful describe had it.
			cert.recheckErr = err
			return cert, nil
		}
		cert = describedPreviewCertificate(arn, described)
	}
	return cert, nil
}

// describedPreviewCertificate is the certificate arn as described: its status
// and, while it is PENDING_VALIDATION, its validation record once ACM shows one.
func describedPreviewCertificate(arn string, described *acm.DescribeCertificateOutput) previewCertificate {
	cert := previewCertificate{arn: arn}
	if described == nil || described.Certificate == nil {
		return cert
	}
	cert.status = described.Certificate.Status
	if cert.status != acmTypes.CertificateStatusPendingValidation {
		return cert
	}
	for _, o := range described.Certificate.DomainValidationOptions {
		if r := o.ResourceRecord; r != nil && aws.ToString(r.Name) != "" && aws.ToString(r.Value) != "" {
			cert.validation = r
			break
		}
	}
	return cert
}

// DeleteDeadCertificates deletes, of the certificates for exactly domain other
// than keepARN, those ACM marked VALIDATION_TIMED_OUT or FAILED and that
// nothing uses: at most maxPreviewCertificateDeletes per call. Each deletion
// and failure is logged; nothing here fails the caller.
func (h *PreviewHostnames) DeleteDeadCertificates(ctx context.Context, domain, keepARN string) {
	if h == nil || domain == "" || h.ACM == nil || ctx.Err() != nil {
		return
	}
	client, err := h.ACM(ctx)
	if err != nil {
		h.logf("Preview certificate for %s: could not list earlier certificates (%s)\n", domain, err)
		return
	}
	var dead []string
	var next *string
	for {
		out, err := client.ListCertificates(ctx, &acm.ListCertificatesInput{
			CertificateStatuses: []acmTypes.CertificateStatus{acmTypes.CertificateStatusValidationTimedOut, acmTypes.CertificateStatusFailed},
			NextToken:           next,
		})
		if err != nil {
			h.logf("Preview certificate for %s: could not list earlier certificates (%s)\n", domain, err)
			return
		}
		if out == nil {
			break
		}
		for _, c := range out.CertificateSummaryList {
			arn := aws.ToString(c.CertificateArn)
			if aws.ToString(c.DomainName) == domain && arn != "" && arn != keepARN {
				dead = append(dead, arn)
			}
		}
		if aws.ToString(out.NextToken) == "" {
			break
		}
		next = out.NextToken
	}
	deleted := 0
	for _, arn := range dead {
		if deleted >= maxPreviewCertificateDeletes || ctx.Err() != nil {
			return
		}
		described, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{CertificateArn: aws.String(arn)})
		if err != nil {
			h.logf("Preview certificate for %s: could not delete the earlier certificate %s (%s)\n", domain, arn, err)
			continue
		}
		if described == nil || described.Certificate == nil || len(described.Certificate.InUseBy) > 0 {
			continue
		}
		status := described.Certificate.Status
		if status != acmTypes.CertificateStatusValidationTimedOut && status != acmTypes.CertificateStatusFailed {
			continue
		}
		if _, err := client.DeleteCertificate(ctx, &acm.DeleteCertificateInput{CertificateArn: aws.String(arn)}); err != nil {
			h.logf("Preview certificate for %s: could not delete the earlier certificate %s (%s)\n", domain, arn, err)
			continue
		}
		deleted++
		h.logf("Preview certificate for %s: deleted the earlier certificate %s (%s)\n", domain, arn, status)
	}
}

// reportValidation reports the validation record of domain's pending
// certificate, its name and value as ACM gives them. Never logs the record.
func (h *PreviewHostnames) reportValidation(domain string, record *acmTypes.ResourceRecord) {
	if h.ReportCertificate == nil {
		return
	}
	if record == nil {
		h.logf("Preview hostnames: ACM hasn't shown the DNS validation record of the certificate for %s yet, so it wasn't reported; it is reported the next time the certificate is checked\n", domain)
		return
	}
	written, err := h.ReportCertificate(domain, aws.ToString(record.Name), aws.ToString(record.Value))
	switch {
	case err != nil:
		h.logf("Preview hostnames: could not report the validation record of the certificate for %s (%s)\n", domain, err)
	case !written:
		h.logf("Preview hostnames: deployment-server didn't write the validation record of the certificate for %s\n", domain)
	default:
		h.logf("Preview hostnames: deployment-server wrote the DNS validation record of the certificate for %s\n", domain)
	}
}

// HostnameResult is how serving a preview at its hostname ended.
type HostnameResult struct {
	// Written is true once deployment-server wrote the hostname's DNS record.
	Written bool
	// Answered is true once https://<hostname> answered.
	Answered bool
	// Err is why it didn't answer.
	Err error
}

// Activate reports hostname, the alias of the distribution at
// distributionDomain, to deployment-server and, once it wrote the hostname's
// record, waits until https://<hostname> answers: every
// PreviewHostnameProbeInterval, for at most PreviewHostnameAnswerLimit.
// Nothing reaches the hostname before the record is written. A hostname that
// answered in this Job for the same distribution isn't reported again.
func (h *PreviewHostnames) Activate(ctx context.Context, previewID, hostname, distributionDomain string) HostnameResult {
	domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(distributionDomain), "."))
	h.mu.Lock()
	again := h.answered[hostname] == domain && domain != ""
	h.mu.Unlock()
	if again {
		return HostnameResult{Written: true, Answered: true}
	}
	written, err := h.reportHostname(ctx, previewID, hostname, domain)
	switch {
	case err != nil:
		err = fmt.Errorf("reporting it to deployment-server failed: %w", err)
	case !written:
		err = errors.New("deployment-server didn't write its DNS record")
	}
	if err != nil {
		h.logf("Preview hostnames: %s isn't served yet (%s); the preview keeps https://%s\n", hostname, err, domain)
		return HostnameResult{Err: err}
	}
	if err := h.waitAnswer(ctx, hostname); err != nil {
		h.logf("Preview hostnames: %s\n", err)
		return HostnameResult{Written: true, Err: err}
	}
	h.mu.Lock()
	if h.answered == nil {
		h.answered = map[string]string{}
	}
	h.answered[hostname] = domain
	h.mu.Unlock()
	h.logf("Preview hostnames: https://%s answers\n", hostname)
	return HostnameResult{Written: true, Answered: true}
}

// reportHostname is ReportHostname, given up once ctx is cancelled.
func (h *PreviewHostnames) reportHostname(ctx context.Context, previewID, hostname, domain string) (bool, error) {
	if h.ReportHostname == nil {
		return false, errors.New("deployment-server can't be told the hostname here")
	}
	type reply struct {
		written bool
		err     error
	}
	done := make(chan reply, 1)
	go func() {
		written, err := h.ReportHostname(previewID, hostname, domain)
		done <- reply{written, err}
	}()
	select {
	case r := <-done:
		return r.written, r.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// errHostnameNoAnswer is the error of a hostname that didn't answer in time,
// last the error of its latest probe. It says 25 minutes whatever
// PreviewHostnameAnswerLimit is, so shortened tests check the same text.
func errHostnameNoAnswer(hostname string, last error) error {
	return fmt.Errorf("https://%s did not answer within 25 minutes (last try: %s)", hostname, probeErrorText(last))
}

// probeErrorText is a probe's error on one line, cut to at most
// previewHostnameProbeErrorMax bytes. A probe's error names only the URL and
// the failure (DNS, TLS, timeout).
func probeErrorText(err error) string {
	if err == nil {
		return "no error"
	}
	text := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(err.Error())
	if len(text) <= previewHostnameProbeErrorMax {
		return text
	}
	cut := previewHostnameProbeErrorMax
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// waitAnswer probes https://<hostname> until it answers, for at most
// PreviewHostnameAnswerLimit, logging every PreviewHostnameWaitLogStep that
// it isn't answering yet, with its latest probe's error.
func (h *PreviewHostnames) waitAnswer(ctx context.Context, hostname string) error {
	answers := h.Answers
	if answers == nil {
		answers = answersHTTPS
	}
	url := "https://" + hostname
	started := time.Now()
	deadline := started.Add(PreviewHostnameAnswerLimit)
	logged := 0
	for {
		last := answers(ctx, url)
		if last == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errHostnameNoAnswer(hostname, last)
		}
		if step := PreviewHostnameWaitLogStep; step > 0 {
			if n := int(time.Since(started) / step); n > logged {
				logged = n
				h.logf("Preview hostnames: %s isn't answering yet after %d minutes (last try: %s); waiting up to 25 minutes\n", url, 5*n, probeErrorText(last))
			}
		}
		wait := PreviewHostnameProbeInterval
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

// answersHTTPS makes one GET to url, following no redirect: nil once any
// response arrived over a verified certificate.
func answersHTTPS(ctx context.Context, url string) error {
	client := &http.Client{
		Timeout: previewHostnameProbeTimeout,
		Transport: &http.Transport{
			Proxy:             http.ProxyFromEnvironment,
			TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// answeredFor reports whether hostname already answered in this Job for the
// distribution at distributionDomain (Activate's cache).
func (h *PreviewHostnames) answeredFor(hostname, distributionDomain string) bool {
	domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(distributionDomain), "."))
	h.mu.Lock()
	defer h.mu.Unlock()
	return domain != "" && h.answered[hostname] == domain
}

// previewServing is how one deploy serves its preview: its Job's hostnames,
// its round's plan (nil outside a stack round) and the run's preview record.
// background, when set (and no plan), runs an activation in the background on
// a context that ends with the agent run, so the deploy doesn't wait for it.
type previewServing struct {
	hostnames  *PreviewHostnames
	plan       *PreviewHostnamePlan
	record     *PreviewRecord
	background func(run func(ctx context.Context))
}

// alias is the hostname the preview previewID, with existing on record, is
// to be served at: the plan's decision, else its own (Choose); nil for none.
func (s previewServing) alias(ctx context.Context, previewID string, existing PreviewState) *PreviewHostname {
	if s.plan != nil {
		return s.plan.Choose(ctx, previewID, existing)
	}
	return s.hostnames.Choose(ctx, existing)
}

// url is the URL of a preview deployed at distributionDomain whose
// distribution carries alias (nil: none): https://<hostname> once it answers
// — both hosts then recorded for the verify tools, the hostname sharing the
// distribution's deploy probe — else https://<distributionDomain>. Under a
// plan it doesn't wait: the activation starts in the background, for the
// round to collect (PreviewHostnamePlan.Wait). With background it doesn't
// wait either: a hostname that already answered for the distribution is used
// at once; otherwise the activation runs in the background, recording both
// hosts once it answers, and this deploy keeps the cloudfront.net URL.
func (s previewServing) url(ctx context.Context, previewID string, alias *PreviewHostname, distributionDomain string) string {
	cloudURL := "https://" + distributionDomain
	if alias == nil || s.hostnames == nil {
		return cloudURL
	}
	if s.plan != nil {
		s.plan.Start(previewID, alias.Hostname, distributionDomain)
		return cloudURL
	}
	if s.background != nil {
		if s.hostnames.answeredFor(alias.Hostname, distributionDomain) {
			return s.served(cloudURL, alias.Hostname)
		}
		s.background(func(ctx context.Context) {
			if s.hostnames.Activate(ctx, previewID, alias.Hostname, distributionDomain).Answered {
				s.served(cloudURL, alias.Hostname)
			}
		})
		return cloudURL
	}
	if !s.hostnames.Activate(ctx, previewID, alias.Hostname, distributionDomain).Answered {
		return cloudURL
	}
	return s.served(cloudURL, alias.Hostname)
}

// refused tells the round's plan that the distribution of the preview
// previewID couldn't be given alias (nil: none was asked), for why: a preview
// the plan wired at its hostname then isn't served there.
func (s previewServing) refused(previewID string, alias *PreviewHostname, why error) {
	if s.plan == nil || alias == nil {
		return
	}
	if why == nil {
		why = errors.New("CloudFront didn't take it")
	}
	s.plan.Refuse(previewID, alias.Hostname, why)
}

// served records the preview at cloudURL as served at hostname too, and
// returns https://<hostname>.
func (s previewServing) served(cloudURL, hostname string) string {
	hostURL := "https://" + hostname
	s.record.AddURL(cloudURL)
	s.record.AddURL(hostURL)
	s.record.ShareProbe(cloudURL, hostURL)
	return hostURL
}

// PreviewHostnamePlan is one stack round's hostnames: what it decided for the
// previews of its stack, and the activations of its deploys, which run
// together in the background while the round deploys on.
type PreviewHostnamePlan struct {
	ctx       context.Context
	hostnames *PreviewHostnames

	mu      sync.Mutex
	decided map[string]*PreviewHostname
	started map[string]*pendingHostname
}

type pendingHostname struct {
	hostname string
	done     chan struct{}
	result   HostnameResult
	// refused is true when no activation runs: the distribution couldn't be
	// given the hostname (Refuse).
	refused bool
}

// ErrAliasRefused is wrapped by a HostnameResult's Err when the preview's
// distribution couldn't be given its hostname, so none was activated.
var ErrAliasRefused = errors.New("its CloudFront distribution couldn't be given the hostname")

// NewPreviewHostnamePlan is a round's plan; its activations stop with ctx.
func NewPreviewHostnamePlan(ctx context.Context, hostnames *PreviewHostnames) *PreviewHostnamePlan {
	return &PreviewHostnamePlan{ctx: ctx, hostnames: hostnames, decided: map[string]*PreviewHostname{}, started: map[string]*pendingHostname{}}
}

// Decide fixes the hostname of the preview previewID: h, or none when h is
// nil. A preview the plan decided nothing for chooses its own (Choose).
func (p *PreviewHostnamePlan) Decide(previewID string, h *PreviewHostname) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.decided[previewID] = h
}

// Choose is the hostname the preview previewID, with existing on record, is
// served at: the plan's decision, else its own (PreviewHostnames.Choose).
func (p *PreviewHostnamePlan) Choose(ctx context.Context, previewID string, existing PreviewState) *PreviewHostname {
	p.mu.Lock()
	decided, ok := p.decided[previewID]
	p.mu.Unlock()
	if ok {
		return decided
	}
	return p.hostnames.Choose(ctx, existing)
}

// Start activates hostname for previewID in the background, once per
// preview and hostname; it replaces a refusal (Refuse).
func (p *PreviewHostnamePlan) Start(previewID, hostname, distributionDomain string) {
	p.mu.Lock()
	if got := p.started[previewID]; got != nil && got.hostname == hostname && !got.refused {
		p.mu.Unlock()
		return
	}
	pending := &pendingHostname{hostname: hostname, done: make(chan struct{})}
	p.started[previewID] = pending
	p.mu.Unlock()
	go func() {
		defer close(pending.done)
		pending.result = p.hostnames.Activate(p.ctx, previewID, hostname, distributionDomain)
	}()
}

// Refuse records that the distribution of previewID, which the plan wired at
// hostname, couldn't be given it, for why: Wait then has that as its result.
// It is a no-op for a preview the plan didn't wire, or whose activation
// already started.
func (p *PreviewHostnamePlan) Refuse(previewID, hostname string, why error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.decided[previewID] == nil || p.started[previewID] != nil {
		return
	}
	done := make(chan struct{})
	close(done)
	p.started[previewID] = &pendingHostname{hostname: hostname, done: done, refused: true,
		result: HostnameResult{Err: fmt.Errorf("%w (%w)", ErrAliasRefused, why)}}
}

// Pending reports whether an activation of previewID's hostname started.
func (p *PreviewHostnamePlan) Pending(previewID string) bool {
	if p == nil || previewID == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started[previewID] != nil
}

// Wait waits for the activation of previewID's hostname: the hostname and how
// it ended; ok is false when none started.
func (p *PreviewHostnamePlan) Wait(previewID string) (string, HostnameResult, bool) {
	if p == nil {
		return "", HostnameResult{}, false
	}
	p.mu.Lock()
	pending := p.started[previewID]
	p.mu.Unlock()
	if pending == nil {
		return "", HostnameResult{}, false
	}
	<-pending.done
	return pending.hostname, pending.result, true
}

// withPreviewAlias gives config h's hostname as an alias, served with its
// certificate, and reports whether config changed. Aliases already there are
// kept; a nil h leaves config as it is. IPv6 is never touched.
func withPreviewAlias(config *cloudfrontTypes.DistributionConfig, h *PreviewHostname) bool {
	if h == nil || config == nil {
		return false
	}
	changed := false
	var items []string
	if config.Aliases != nil {
		items = config.Aliases.Items
	}
	if !hasAlias(items, h.Hostname) {
		items = append(append([]string{}, items...), h.Hostname)
		changed = true
	}
	if changed || config.Aliases == nil {
		config.Aliases = &cloudfrontTypes.Aliases{Quantity: aws.Int32(int32(len(items))), Items: items}
	}
	v := config.ViewerCertificate
	if v == nil || aws.ToString(v.ACMCertificateArn) != h.CertificateArn || v.SSLSupportMethod != cloudfrontTypes.SSLSupportMethodSniOnly ||
		v.MinimumProtocolVersion != cloudfrontTypes.MinimumProtocolVersionTLSv122021 || aws.ToBool(v.CloudFrontDefaultCertificate) {
		config.ViewerCertificate = &cloudfrontTypes.ViewerCertificate{
			ACMCertificateArn:      aws.String(h.CertificateArn),
			SSLSupportMethod:       cloudfrontTypes.SSLSupportMethodSniOnly,
			MinimumProtocolVersion: cloudfrontTypes.MinimumProtocolVersionTLSv122021,
		}
		changed = true
	}
	return changed
}

func hasAlias(items []string, hostname string) bool {
	for _, a := range items {
		if strings.EqualFold(a, hostname) {
			return true
		}
	}
	return false
}
