package commands

import (
	"context"
	"io"
	"time"

	"github.com/deployment-io/deployment-runner-kit/cloud_api_clients"
	"github.com/deployment-io/deployment-runner-kit/enums/iam_policy_enums"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/enums/region_enums"
	"github.com/deployment-io/deployment-runner-kit/iam_policies"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner/agenttools"
	runnerclient "github.com/deployment-io/deployment-runner/client"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"github.com/deployment-io/deployment-runner/utils"
)

// reportPreviewCertificateTimeout bounds one ReportPreviewCertificateV1 call.
const reportPreviewCertificateTimeout = 30 * time.Second

// The preview hostnames' RPCs and grant; tests replace them.
var (
	reportPreviewCertificateRPC = func(organizationID string, args task_previews.ReportPreviewCertificateArgsV1, timeout time.Duration) (bool, error) {
		reply, err := runnerclient.Get().ReportPreviewCertificate(organizationID, args, timeout)
		return reply.Written, err
	}
	reportPreviewHostnameRPC = func(organizationID string, args task_previews.ReportPreviewHostnameArgsV1, timeout time.Duration) (bool, error) {
		reply, err := runnerclient.Get().ReportPreviewHostname(organizationID, args, timeout)
		return reply.Written, err
	}
	// grantPreviewACMAccess self-grants this runner the ACM policy, with the
	// arguments grantPreviewDeployAccess grants the static-site one with.
	grantPreviewACMAccess = func(parameters map[string]interface{}) error {
		organizationID, err := jobs.GetParameterValue[string](parameters, parameters_enums.OrganizationIDNamespace)
		if err != nil {
			return err
		}
		runnerData := utils.RunnerData.Get()
		return iam_policies.AddAwsPolicyForDeploymentRunner(iam_policy_enums.AwsCertificateManager,
			runnerData.OsType.String(), runnerData.CpuArchEnum.String(), organizationID,
			runnerData.RunnerRegion, runnerData.Mode, runnerData.TargetCloud)
	}
	// buildPreviewACM is the ACM client of the region of parameters.
	buildPreviewACM = func(parameters map[string]interface{}) (agenttools.PreviewACM, error) {
		return cloud_api_clients.GetAcmClient(parameters)
	}
)

// newPreviewHostnames is what serves the previews of the Job of parameters at
// their hostnames: its ACM grant and client, and deployment-server's report
// RPCs for its Task and Job.
func newPreviewHostnames(ctx commandUtils.TaskJobContext, parameters map[string]interface{}, logs io.Writer) *agenttools.PreviewHostnames {
	jobID, _ := jobs.GetParameterValue[string](parameters, parameters_enums.JobID)
	orgID, taskID := ctx.OrganizationID, ctx.TaskID
	return &agenttools.PreviewHostnames{
		GrantACM: func(c context.Context) error { return ensurePreviewACMAccess(c, parameters) },
		ACM: func(context.Context) (agenttools.PreviewACM, error) {
			return buildPreviewACM(previewACMParameters(parameters))
		},
		ReportCertificate: func(certificateDomain, name, value string) (bool, error) {
			args := task_previews.ReportPreviewCertificateArgsV1{TaskID: taskID, JobID: jobID, CertificateDomain: certificateDomain, ValidationName: name, ValidationValue: value}
			if err := args.Validate(); err != nil {
				return false, err
			}
			return reportPreviewCertificateRPC(orgID, args, reportPreviewCertificateTimeout)
		},
		ReportHostname: func(previewID, hostname, distributionDomain string) (bool, error) {
			args := task_previews.ReportPreviewHostnameArgsV1{TaskID: taskID, JobID: jobID, PreviewID: previewID, Hostname: hostname, DistributionDomain: distributionDomain}
			if err := args.Validate(); err != nil {
				return false, err
			}
			return reportPreviewHostnameRPC(orgID, args, agenttools.ReportPreviewHostnameTimeout)
		},
		Logs: logs,
	}
}

// ensurePreviewACMAccess is grantPreviewACMAccess, given up (it finishes in
// the background) once ctx is cancelled, as ensurePreviewDeployAccess is.
func ensurePreviewACMAccess(ctx context.Context, parameters map[string]interface{}) error {
	granted := make(chan error, 1)
	go func() { granted <- grantPreviewACMAccess(parameters) }()
	select {
	case err := <-granted:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// previewACMParameters is a copy of parameters in us-east-1, the region of the
// certificates CloudFront uses; the Job's own are left as they are.
func previewACMParameters(parameters map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(parameters)+2)
	for k, v := range parameters {
		out[k] = v
	}
	if r, err := region_enums.GetType(cloudfrontRegion); err == nil {
		jobs.SetParameterValue[int64](out, parameters_enums.Region, int64(r))
		jobs.SetParameterValue[int64](out, parameters_enums.CertificateRegion, int64(r))
	}
	return out
}
