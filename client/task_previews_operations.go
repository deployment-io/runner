package client

import (
	"net/rpc"
	"runtime"
	"time"

	"github.com/deployment-io/deployment-runner-kit/task_previews"
)

// EnsureTaskPreview asks deployment-server to find-or-create the task's ephemeral
// preview environment and, within it, the lean Deployment for one service, returning
// the ids the runner deploys into. Idempotent — safe to call on every deploy. The
// runner's identity (cloud account, region, arch, os) is sent the same way as the
// job poll so the server pins the ephemeral env to this runner. serviceType is a
// task_previews.ServiceType* token; productionServiceName is the production
// deployment the preview is built like ("" for none), which deployment-server
// names the preview's hostname after. The reply carries the preview's id, its
// persisted CloudFront distribution, the hostname deployment-server assigned it
// (if any) and, for a web service, its name and the AWS resources a prior deploy
// persisted.
func (r *RunnerClient) EnsureTaskPreview(organizationID, taskID, serviceName, serviceType, productionServiceName string) (task_previews.EnsureTaskPreviewReplyV1, error) {
	if !r.isConnected {
		return task_previews.EnsureTaskPreviewReplyV1{}, ErrConnection
	}
	args := task_previews.EnsureTaskPreviewArgsV1{}
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	args.TaskID = taskID
	args.CloudAccountID = r.cloudAccountID
	args.Region = r.runnerRegion
	args.GoArch = runtime.GOARCH
	args.GoOS = runtime.GOOS
	args.ServiceName = serviceName
	args.ServiceType = serviceType
	args.ProductionServiceName = productionServiceName
	var reply task_previews.EnsureTaskPreviewReplyV1
	if err := r.c.Call("TaskPreviews.EnsureV1", args, &reply); err != nil {
		return task_previews.EnsureTaskPreviewReplyV1{}, err
	}
	return reply, nil
}

// ListTaskPreviews returns the previews of the task's active ephemeral preview
// environment (one per service that has a URL, sorted by service name) — empty when
// the task has none. Used to validate the URLs the agent's preview tools fetch and to
// list the previews in the task's pull request body.
func (r *RunnerClient) ListTaskPreviews(organizationID, taskID string) ([]task_previews.TaskPreviewV1, error) {
	if !r.isConnected {
		return nil, ErrConnection
	}
	args := task_previews.ListTaskPreviewsArgsV1{}
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	args.TaskID = taskID
	var reply task_previews.ListTaskPreviewsReplyV1
	if err := r.c.Call("TaskPreviews.ListV1", args, &reply); err != nil {
		return nil, err
	}
	return reply.Previews, nil
}

// StaticSiteBuildSettings returns how the org deploys the repository at cloneURL as a
// static site (empty Sites when deployment.io doesn't) and, when it does, the org's
// preview configuration. The reply carries the configuration's values: never log it.
//
// Like SaveInfraContext, the call runs over its own connection whose deadline is
// timeout from now, so a stalled request fails instead of holding the agent's tool
// call (or the shared connection).
func (r *RunnerClient) StaticSiteBuildSettings(organizationID, taskID, cloneURL string, timeout time.Duration) (task_previews.StaticSiteBuildSettingsReplyV1, error) {
	if !r.isConnected || r.dial == nil {
		return task_previews.StaticSiteBuildSettingsReplyV1{}, ErrConnection
	}
	deadline := time.Now().Add(timeout)
	conn, err := r.dial(timeout)
	if err != nil {
		return task_previews.StaticSiteBuildSettingsReplyV1{}, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return task_previews.StaticSiteBuildSettingsReplyV1{}, err
	}
	c := rpc.NewClient(conn)
	defer c.Close()
	args := task_previews.StaticSiteBuildSettingsArgsV1{}
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	args.TaskID = taskID
	args.CloneURL = cloneURL
	var reply task_previews.StaticSiteBuildSettingsReplyV1
	if err := c.Call("TaskPreviews.StaticSiteBuildSettingsV1", args, &reply); err != nil {
		return task_previews.StaticSiteBuildSettingsReplyV1{}, err
	}
	return reply, nil
}

// WebServicePreviewSettings returns how the org deploys the repository at cloneURL as
// a web service (empty Services when deployment.io deploys none built from a
// Dockerfile), the org's preview configuration and deployment.io's network in this
// runner's cloud account and region. The reply carries the configuration's values:
// never log it.
//
// Like StaticSiteBuildSettings, the call runs over its own connection whose deadline
// is timeout from now.
func (r *RunnerClient) WebServicePreviewSettings(organizationID, taskID, cloneURL string, timeout time.Duration) (task_previews.WebServicePreviewSettingsReplyV1, error) {
	if !r.isConnected || r.dial == nil {
		return task_previews.WebServicePreviewSettingsReplyV1{}, ErrConnection
	}
	deadline := time.Now().Add(timeout)
	conn, err := r.dial(timeout)
	if err != nil {
		return task_previews.WebServicePreviewSettingsReplyV1{}, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return task_previews.WebServicePreviewSettingsReplyV1{}, err
	}
	c := rpc.NewClient(conn)
	defer c.Close()
	args := task_previews.WebServicePreviewSettingsArgsV1{}
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	args.TaskID = taskID
	args.CloneURL = cloneURL
	args.CloudAccountID = r.cloudAccountID
	args.Region = r.runnerRegion
	var reply task_previews.WebServicePreviewSettingsReplyV1
	if err := c.Call("TaskPreviews.WebServicePreviewSettingsV1", args, &reply); err != nil {
		return task_previews.WebServicePreviewSettingsReplyV1{}, err
	}
	return reply, nil
}

// StackWiring returns how the Task's frontends reach its APIs in production: per
// static-site and web-service deployment pair, the NAMES of the frontend's variables
// that hold the API's address (with the URL's path) and of the API's variables that
// list the frontend's origin. repositories are every repository of the Task. The
// reply carries names, paths and separators only; still, never log a path.
//
// Like StaticSiteBuildSettings, the call runs over its own connection whose deadline
// is timeout from now.
func (r *RunnerClient) StackWiring(organizationID, taskID string, repositories []task_previews.StackRepositoryV1, timeout time.Duration) (task_previews.StackWiringReplyV1, error) {
	if !r.isConnected || r.dial == nil {
		return task_previews.StackWiringReplyV1{}, ErrConnection
	}
	deadline := time.Now().Add(timeout)
	conn, err := r.dial(timeout)
	if err != nil {
		return task_previews.StackWiringReplyV1{}, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return task_previews.StackWiringReplyV1{}, err
	}
	c := rpc.NewClient(conn)
	defer c.Close()
	args := task_previews.StackWiringArgsV1{}
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	args.TaskID = taskID
	args.Repositories = repositories
	var reply task_previews.StackWiringReplyV1
	if err := c.Call("TaskPreviews.StackWiringV1", args, &reply); err != nil {
		return task_previews.StackWiringReplyV1{}, err
	}
	return reply, nil
}

// CompanionBackends returns the web services outside the Task that its static
// sites call in production — its companion backends, to deploy unchanged previews
// of from their production branch — and the frontend variables that link to one
// whose preview won't be deployed, and why. repositories are every repository of
// the Task; frontends the static-site deployments its site previews are built
// like; region the runner's. The reply carries names only, never a value.
//
// Like StackWiring, the call runs over its own connection whose deadline is
// timeout from now.
func (r *RunnerClient) CompanionBackends(organizationID, taskID string, repositories []task_previews.StackRepositoryV1, frontends []task_previews.CompanionFrontendV1, region string, timeout time.Duration) (task_previews.CompanionBackendsReplyV1, error) {
	if !r.isConnected || r.dial == nil {
		return task_previews.CompanionBackendsReplyV1{}, ErrConnection
	}
	deadline := time.Now().Add(timeout)
	conn, err := r.dial(timeout)
	if err != nil {
		return task_previews.CompanionBackendsReplyV1{}, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return task_previews.CompanionBackendsReplyV1{}, err
	}
	c := rpc.NewClient(conn)
	defer c.Close()
	args := task_previews.CompanionBackendsArgsV1{}
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	args.TaskID = taskID
	args.Repositories = repositories
	args.Frontends = frontends
	args.Region = region
	var reply task_previews.CompanionBackendsReplyV1
	if err := c.Call("TaskPreviews.CompanionBackendsV1", args, &reply); err != nil {
		return task_previews.CompanionBackendsReplyV1{}, err
	}
	return reply, nil
}

// SaveTestUsers sends deployment-server the test users of one backend preview
// (args.Users, replacing those it stores for args.PreviewID; none clears them).
// The caller has validated args. args carries the users' passwords and the
// runner's token: never log it or the error's text alongside it.
//
// Like StaticSiteBuildSettings, the call runs over its own connection whose
// deadline is timeout from now, so a stalled request fails instead of holding
// the deploy.
func (r *RunnerClient) SaveTestUsers(organizationID string, args task_previews.SaveTestUsersArgsV1, timeout time.Duration) (task_previews.SaveTestUsersReplyV1, error) {
	if !r.isConnected || r.dial == nil {
		return task_previews.SaveTestUsersReplyV1{}, ErrConnection
	}
	deadline := time.Now().Add(timeout)
	conn, err := r.dial(timeout)
	if err != nil {
		return task_previews.SaveTestUsersReplyV1{}, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return task_previews.SaveTestUsersReplyV1{}, err
	}
	c := rpc.NewClient(conn)
	defer c.Close()
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	var reply task_previews.SaveTestUsersReplyV1
	if err := c.Call("TaskPreviews.SaveTestUsersV1", args, &reply); err != nil {
		return task_previews.SaveTestUsersReplyV1{}, err
	}
	return reply, nil
}

// ReportPreviewCertificate sends deployment-server the DNS validation record of
// the organization's preview certificate (TaskPreviews.ReportPreviewCertificateV1),
// which it writes. The caller has validated args. Like SaveTestUsers, the call
// runs over its own connection whose deadline is timeout from now.
func (r *RunnerClient) ReportPreviewCertificate(organizationID string, args task_previews.ReportPreviewCertificateArgsV1, timeout time.Duration) (task_previews.ReportPreviewCertificateReplyV1, error) {
	var reply task_previews.ReportPreviewCertificateReplyV1
	c, err := r.dialWithin(timeout)
	if err != nil {
		return reply, err
	}
	defer c.Close()
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	if err := c.Call("TaskPreviews.ReportPreviewCertificateV1", args, &reply); err != nil {
		return task_previews.ReportPreviewCertificateReplyV1{}, err
	}
	return reply, nil
}

// ReportOrganizationPreviewCertificate sends deployment-server the DNS
// validation record of the organization's preview certificate from an Ensure
// preview certificate Job
// (TaskPreviews.ReportOrganizationPreviewCertificateV1), which it writes. The
// caller has validated args. Like ReportPreviewCertificate, the call runs over
// its own connection whose deadline is timeout from now.
func (r *RunnerClient) ReportOrganizationPreviewCertificate(organizationID string, args task_previews.ReportOrganizationPreviewCertificateArgsV1, timeout time.Duration) (task_previews.ReportOrganizationPreviewCertificateReplyV1, error) {
	var reply task_previews.ReportOrganizationPreviewCertificateReplyV1
	c, err := r.dialWithin(timeout)
	if err != nil {
		return reply, err
	}
	defer c.Close()
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	if err := c.Call("TaskPreviews.ReportOrganizationPreviewCertificateV1", args, &reply); err != nil {
		return task_previews.ReportOrganizationPreviewCertificateReplyV1{}, err
	}
	return reply, nil
}

// ReportPreviewHostname sends deployment-server a preview's hostname and the
// domain of the CloudFront distribution that serves it
// (TaskPreviews.ReportPreviewHostnameV1). deployment-server writes the
// hostname's DNS record and replies once it is live, so the call can be
// silent for minutes: timeout bounds it. The caller has validated args.
func (r *RunnerClient) ReportPreviewHostname(organizationID string, args task_previews.ReportPreviewHostnameArgsV1, timeout time.Duration) (task_previews.ReportPreviewHostnameReplyV1, error) {
	var reply task_previews.ReportPreviewHostnameReplyV1
	c, err := r.dialWithin(timeout)
	if err != nil {
		return reply, err
	}
	defer c.Close()
	args.OrganizationID = r.GetComputedOrganizationID(organizationID)
	args.Token = r.token
	if err := c.Call("TaskPreviews.ReportPreviewHostnameV1", args, &reply); err != nil {
		return task_previews.ReportPreviewHostnameReplyV1{}, err
	}
	return reply, nil
}

// dialWithin is an RPC client over a connection of its own whose deadline is
// timeout from now.
func (r *RunnerClient) dialWithin(timeout time.Duration) (*rpc.Client, error) {
	if !r.isConnected || r.dial == nil {
		return nil, ErrConnection
	}
	deadline := time.Now().Add(timeout)
	conn, err := r.dial(timeout)
	if err != nil {
		return nil, err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	return rpc.NewClient(conn), nil
}
