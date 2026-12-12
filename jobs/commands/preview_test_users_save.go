package commands

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner/agenttools"
	runnerclient "github.com/deployment-io/deployment-runner/client"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
)

// saveTestUsersTimeout bounds one TaskPreviews.SaveTestUsersV1 call; a call that
// takes longer failed.
const saveTestUsersTimeout = 20 * time.Second

// The fixed reasons a preview's test users weren't saved. The Job log names
// one of them, never the error's text.
const (
	saveTestUsersInvalid     = "invalid test users"
	saveTestUsersUnsupported = "deployment-server doesn't support saving test users yet"
	saveTestUsersFailed      = "save failed"
)

// sendTestUsers sends validated args to deployment-server.
type sendTestUsers func(organizationID string, args task_previews.SaveTestUsersArgsV1, timeout time.Duration) error

// sendTestUsersRPC is TaskPreviews.SaveTestUsersV1; tests replace it.
var sendTestUsersRPC sendTestUsers = func(organizationID string, args task_previews.SaveTestUsersArgsV1, timeout time.Duration) error {
	_, err := runnerclient.Get().SaveTestUsers(organizationID, args, timeout)
	return err
}

// previewTestUsersSaver sends deployment-server the test users of each backend
// preview the Job deploys (DeployWebServicePreviewDeps.SaveTestUsers). A save
// that fails is one Job log line naming the preview, its roles and a fixed
// reason; it never fails the deploy.
type previewTestUsersSaver struct {
	orgID, taskID, jobID string
	logs                 io.Writer
	send                 sendTestUsers
}

// newPreviewTestUsersSaver is the saver of the Job of parameters.
func newPreviewTestUsersSaver(ctx commandUtils.TaskJobContext, parameters map[string]interface{}, logs io.Writer) previewTestUsersSaver {
	jobID, _ := jobs.GetParameterValue[string](parameters, parameters_enums.JobID)
	return previewTestUsersSaver{orgID: ctx.OrganizationID, taskID: ctx.TaskID, jobID: jobID, logs: logs, send: sendTestUsersRPC}
}

// save sends users as the test users of the preview previewID, replacing those
// stored for it.
func (s previewTestUsersSaver) save(previewID string, users []agenttools.PreviewTestUser) {
	args := task_previews.SaveTestUsersArgsV1{TaskID: s.taskID, JobID: s.jobID, PreviewID: previewID, Users: make([]task_previews.PreviewTestUserV1, 0, len(users))}
	roles := make([]string, 0, len(users))
	for _, u := range users {
		args.Users = append(args.Users, task_previews.PreviewTestUserV1{Role: u.Role, Email: u.Email, Password: u.Password})
		roles = append(roles, u.Role)
	}
	reason := ""
	if args.Validate() != nil {
		reason = saveTestUsersInvalid
	} else if err := s.send(s.orgID, args, saveTestUsersTimeout); err != nil {
		reason = saveTestUsersFailed
		if strings.Contains(err.Error(), "can't find method") {
			reason = saveTestUsersUnsupported
		}
	}
	if reason == "" || s.logs == nil {
		return
	}
	named := "none"
	if len(roles) > 0 {
		named = strings.Join(roles, ", ")
	}
	io.WriteString(s.logs, fmt.Sprintf("Preview test users of preview %s (roles: %s) weren't saved: %s\n", previewID, named, reason))
}
