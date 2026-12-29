package commands

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner/agenttools"
	runnerclient "github.com/deployment-io/deployment-runner/client"
)

// ensurePreviewCertificateTimeout bounds the Job's IAM grant and ACM calls.
const ensurePreviewCertificateTimeout = 5 * time.Minute

// ensurePreviewCertificateRecordWait is how long the Job waits for ACM to show
// a pending certificate's DNS validation record, within
// ensurePreviewCertificateTimeout with the grant, the list, the request and
// the report.
const ensurePreviewCertificateRecordWait = 2 * time.Minute

// previewCertificateRecordWait is the wait the Job uses; tests shorten it.
var previewCertificateRecordWait = ensurePreviewCertificateRecordWait

// reportOrganizationPreviewCertificateRPC is
// TaskPreviews.ReportOrganizationPreviewCertificateV1; tests replace it.
var reportOrganizationPreviewCertificateRPC = func(organizationID string, args task_previews.ReportOrganizationPreviewCertificateArgsV1, timeout time.Duration) (bool, error) {
	reply, err := runnerclient.Get().ReportOrganizationPreviewCertificate(organizationID, args, timeout)
	return reply.Written, err
}

// EnsurePreviewCertificate finds or requests the organization's preview
// certificate (*.<slug>.deploymentpreview.com) in ACM us-east-1 of this
// runner's account, as a Task Job does before its first preview, and reports
// its DNS validation record while it awaits validation. deployment-server
// creates the Job when the runner's controller first connects, so the
// certificate is issued by the organization's first Task preview.
//
// It never waits for issuance, but waits up to
// ensurePreviewCertificateRecordWait for ACM to show a pending certificate's
// validation record; once the certificate is issued it deletes the domain's
// dead (VALIDATION_TIMED_OUT, FAILED) certificates. It touches nothing but
// the ACM grant and ACM.
// A certificate it couldn't reach is logged and the Job still succeeds: the
// next Task Job asks for it again.
type EnsurePreviewCertificate struct{}

func (e *EnsurePreviewCertificate) Run(parameters map[string]interface{}, logsWriter io.Writer) (map[string]interface{}, error) {
	organizationID, err := jobs.GetParameterValue[string](parameters, parameters_enums.OrganizationIDNamespace)
	if err != nil || organizationID == "" {
		return parameters, fmt.Errorf("ensure preview certificate: the organization id is missing")
	}
	jobID, err := jobs.GetParameterValue[string](parameters, parameters_enums.JobID)
	if err != nil || jobID == "" {
		return parameters, fmt.Errorf("ensure preview certificate: the job id is missing")
	}
	domain, err := jobs.GetParameterValue[string](parameters, parameters_enums.PreviewCertificateDomain)
	if err != nil || domain == "" {
		return parameters, fmt.Errorf("ensure preview certificate: the certificate domain is missing")
	}

	hostnames := &agenttools.PreviewHostnames{
		GrantACM: func(c context.Context) error { return ensurePreviewACMAccess(c, parameters) },
		ACM: func(context.Context) (agenttools.PreviewACM, error) {
			return buildPreviewACM(previewACMParameters(parameters))
		},
		ReportCertificate: func(certificateDomain, name, value string) (bool, error) {
			args := task_previews.ReportOrganizationPreviewCertificateArgsV1{JobID: jobID, CertificateDomain: certificateDomain, ValidationName: name, ValidationValue: value}
			if err := args.Validate(); err != nil {
				return false, err
			}
			return reportOrganizationPreviewCertificateRPC(organizationID, args, reportPreviewCertificateTimeout)
		},
		Logs:                 logsWriter,
		ValidationRecordWait: previewCertificateRecordWait,
	}
	ctx, cancel := context.WithTimeout(context.Background(), ensurePreviewCertificateTimeout)
	defer cancel()
	if arn := hostnames.IssuedCertificate(ctx, domain); arn != "" {
		hostnames.DeleteDeadCertificates(ctx, domain, arn)
		io.WriteString(logsWriter, fmt.Sprintf("Preview certificate for %s: issued\n", domain))
	} else {
		io.WriteString(logsWriter, fmt.Sprintf("Preview certificate for %s: not issued yet (see the lines above); it is issued once its DNS validation record is in place, usually within 30 minutes\n", domain))
	}
	return parameters, nil
}
