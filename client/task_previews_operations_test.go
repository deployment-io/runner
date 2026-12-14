package client

import (
	"net"
	"net/rpc"
	"reflect"
	"testing"
	"time"

	"github.com/deployment-io/deployment-runner-kit/task_previews"
)

// fakeTaskPreviews stands in for deployment-server's TaskPreviews service.
type fakeTaskPreviews struct {
	got   chan task_previews.StackWiringArgsV1
	reply task_previews.StackWiringReplyV1

	gotCompanions   chan task_previews.CompanionBackendsArgsV1
	companionsReply task_previews.CompanionBackendsReplyV1

	gotTestUsers chan task_previews.SaveTestUsersArgsV1
	// stallTestUsers, when set, holds SaveTestUsersV1 until it's closed.
	stallTestUsers chan struct{}

	gotCertificate chan task_previews.ReportPreviewCertificateArgsV1
	gotHostname    chan task_previews.ReportPreviewHostnameArgsV1
	// stallHostname, when set, holds ReportPreviewHostnameV1 until it's closed.
	stallHostname chan struct{}
}

func (f *fakeTaskPreviews) ReportPreviewCertificateV1(args *task_previews.ReportPreviewCertificateArgsV1, reply *task_previews.ReportPreviewCertificateReplyV1) error {
	f.gotCertificate <- *args
	reply.Written = true
	return nil
}

func (f *fakeTaskPreviews) ReportPreviewHostnameV1(args *task_previews.ReportPreviewHostnameArgsV1, reply *task_previews.ReportPreviewHostnameReplyV1) error {
	if f.stallHostname != nil {
		<-f.stallHostname
	}
	f.gotHostname <- *args
	reply.Written = true
	return nil
}

func (f *fakeTaskPreviews) SaveTestUsersV1(args *task_previews.SaveTestUsersArgsV1, reply *task_previews.SaveTestUsersReplyV1) error {
	if f.stallTestUsers != nil {
		<-f.stallTestUsers
	}
	f.gotTestUsers <- *args
	reply.Stored = len(args.Users)
	return nil
}

func (f *fakeTaskPreviews) CompanionBackendsV1(args *task_previews.CompanionBackendsArgsV1, reply *task_previews.CompanionBackendsReplyV1) error {
	f.gotCompanions <- *args
	*reply = f.companionsReply
	return nil
}

func (f *fakeTaskPreviews) StackWiringV1(args *task_previews.StackWiringArgsV1, reply *task_previews.StackWiringReplyV1) error {
	f.got <- *args
	*reply = f.reply
	return nil
}

// StackWiring calls TaskPreviews.StackWiringV1 on its own connection with the
// runner's token, the Task and every repository.
func TestStackWiringCallsTheMethodOnItsOwnConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	link := task_previews.StackLinkV1{FrontendRepository: "0-acme/web", Frontend: "web", APIRepository: "1-acme/api", API: "api",
		APIURLVariables: []task_previews.StackURLVariableV1{{Name: "VITE_API_URL", Path: "/v1"}}}
	f := &fakeTaskPreviews{got: make(chan task_previews.StackWiringArgsV1, 1), reply: task_previews.StackWiringReplyV1{Links: []task_previews.StackLinkV1{link}}}
	srv := rpc.NewServer()
	if err := srv.RegisterName("TaskPreviews", f); err != nil {
		t.Fatal(err)
	}
	go srv.Accept(listener)

	r := &RunnerClient{isConnected: true, token: "tok", dial: dialerFor(Options{Service: listener.Addr().String()})}
	repos := []task_previews.StackRepositoryV1{{Repository: "0-acme/web", CloneURL: "https://github.com/acme/web.git"}, {Repository: "1-acme/api", CloneURL: "https://github.com/acme/api.git"}}
	reply, err := r.StackWiring("org", "task", repos, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reply.Links, []task_previews.StackLinkV1{link}) {
		t.Errorf("reply = %+v", reply)
	}
	got := <-f.got
	if got.Token != "tok" || got.OrganizationID != "org" || got.TaskID != "task" || !reflect.DeepEqual(got.Repositories, repos) {
		t.Errorf("args = %+v", got)
	}
}

func TestStackWiringWhenDisconnected(t *testing.T) {
	if _, err := (&RunnerClient{}).StackWiring("org", "task", nil, time.Second); err != ErrConnection {
		t.Errorf("err = %v, want ErrConnection", err)
	}
}

// CompanionBackends calls TaskPreviews.CompanionBackendsV1 on its own connection
// with the runner's token, the Task, every repository, the frontends and the
// region.
func TestCompanionBackendsCallsTheMethodOnItsOwnConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	want := task_previews.CompanionBackendsReplyV1{
		Companions:  []task_previews.CompanionBackendV1{{DeploymentID: "d1", API: "app-server"}},
		NotDeployed: []task_previews.CompanionNotDeployedV1{{FrontendRepository: "0-acme/web", Frontend: "web", Variable: "VITE_X", Reason: task_previews.ReasonAmbiguous}},
	}
	f := &fakeTaskPreviews{gotCompanions: make(chan task_previews.CompanionBackendsArgsV1, 1), companionsReply: want}
	srv := rpc.NewServer()
	if err := srv.RegisterName("TaskPreviews", f); err != nil {
		t.Fatal(err)
	}
	go srv.Accept(listener)

	r := &RunnerClient{isConnected: true, token: "tok", dial: dialerFor(Options{Service: listener.Addr().String()})}
	repos := []task_previews.StackRepositoryV1{{Repository: "0-acme/web", CloneURL: "https://github.com/acme/web.git"}}
	frontends := []task_previews.CompanionFrontendV1{{Repository: "0-acme/web", Frontend: "web", Environment: "Production"}}
	reply, err := r.CompanionBackends("org", "task", repos, frontends, "eu-west-1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reply, want) {
		t.Errorf("reply = %+v", reply)
	}
	got := <-f.gotCompanions
	if got.Token != "tok" || got.OrganizationID != "org" || got.TaskID != "task" || got.Region != "eu-west-1" ||
		!reflect.DeepEqual(got.Repositories, repos) || !reflect.DeepEqual(got.Frontends, frontends) {
		t.Errorf("args = %+v", got)
	}
}

func TestCompanionBackendsWhenDisconnected(t *testing.T) {
	if _, err := (&RunnerClient{}).CompanionBackends("org", "task", nil, nil, "eu-west-1", time.Second); err != ErrConnection {
		t.Errorf("err = %v, want ErrConnection", err)
	}
}

// SaveTestUsers calls TaskPreviews.SaveTestUsersV1 on its own connection with
// the runner's token and every user's password (gob ignores json:"-"); a
// server that doesn't answer within the timeout fails the call.
func TestSaveTestUsersCallsTheMethodOnItsOwnConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	f := &fakeTaskPreviews{gotTestUsers: make(chan task_previews.SaveTestUsersArgsV1, 1)}
	srv := rpc.NewServer()
	if err := srv.RegisterName("TaskPreviews", f); err != nil {
		t.Fatal(err)
	}
	go srv.Accept(listener)

	r := &RunnerClient{isConnected: true, token: "tok", dial: dialerFor(Options{Service: listener.Addr().String()})}
	users := []task_previews.PreviewTestUserV1{{Role: "admin", Email: "qa-admin-p1@example.com", Password: "pw-admin"}}
	args := task_previews.SaveTestUsersArgsV1{TaskID: "task", JobID: "job", PreviewID: "p1", Users: users}
	reply, err := r.SaveTestUsers("org", args, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Stored != 1 {
		t.Errorf("reply = %+v", reply)
	}
	got := <-f.gotTestUsers
	if got.Token != "tok" || got.OrganizationID != "org" || got.TaskID != "task" || got.JobID != "job" || got.PreviewID != "p1" ||
		!reflect.DeepEqual(got.Users, users) {
		t.Errorf("args = %+v", got)
	}

	f.stallTestUsers = make(chan struct{})
	defer close(f.stallTestUsers)
	if _, err := r.SaveTestUsers("org", args, 100*time.Millisecond); err == nil {
		t.Error("a stalled call succeeded")
	}
	if _, err := (&RunnerClient{}).SaveTestUsers("org", args, time.Second); err != ErrConnection {
		t.Errorf("disconnected: err = %v, want ErrConnection", err)
	}
}

// The two preview hostname reports call their methods on their own
// connections with the runner's token and return Written; a hostname report
// that isn't answered within its timeout fails.
func TestPreviewHostnameReportsCallTheirMethods(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	f := &fakeTaskPreviews{gotCertificate: make(chan task_previews.ReportPreviewCertificateArgsV1, 1), gotHostname: make(chan task_previews.ReportPreviewHostnameArgsV1, 1)}
	srv := rpc.NewServer()
	if err := srv.RegisterName("TaskPreviews", f); err != nil {
		t.Fatal(err)
	}
	go srv.Accept(listener)
	r := &RunnerClient{isConnected: true, token: "tok", dial: dialerFor(Options{Service: listener.Addr().String()})}

	cert := task_previews.ReportPreviewCertificateArgsV1{TaskID: "task", JobID: "job", CertificateDomain: "*.o.deploymentpreview.com",
		ValidationName: "_a.o.deploymentpreview.com.", ValidationValue: "_b.acm-validations.aws."}
	if reply, err := r.ReportPreviewCertificate("org", cert, 5*time.Second); err != nil || !reply.Written {
		t.Fatalf("certificate: %+v, %v", reply, err)
	}
	got := <-f.gotCertificate
	want := cert
	want.Token, want.OrganizationID = "tok", "org"
	if got != want {
		t.Errorf("certificate args = %+v", got)
	}

	host := task_previews.ReportPreviewHostnameArgsV1{TaskID: "task", JobID: "job", PreviewID: "p1", Hostname: "api-t.o.deploymentpreview.com", DistributionDomain: "d1.cloudfront.net"}
	if reply, err := r.ReportPreviewHostname("org", host, 5*time.Second); err != nil || !reply.Written {
		t.Fatalf("hostname: %+v, %v", reply, err)
	}
	gotHost := <-f.gotHostname
	wantHost := host
	wantHost.Token, wantHost.OrganizationID = "tok", "org"
	if gotHost != wantHost {
		t.Errorf("hostname args = %+v", gotHost)
	}

	f.stallHostname = make(chan struct{})
	defer close(f.stallHostname)
	if _, err := r.ReportPreviewHostname("org", host, 100*time.Millisecond); err == nil {
		t.Error("a stalled hostname report succeeded")
	}
	if _, err := (&RunnerClient{}).ReportPreviewCertificate("org", cert, time.Second); err != ErrConnection {
		t.Errorf("disconnected: err = %v, want ErrConnection", err)
	}
}
