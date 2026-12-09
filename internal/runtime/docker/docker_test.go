package docker

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"launchpad/internal/runtime"
)

const testImage = "nginx:alpine"

func newRuntime(t *testing.T) (*DockerRuntime, *client.Client) {
	t.Helper()
	if os.Getenv("LAUNCHPAD_DOCKER_TESTS") == "" {
		t.Skip("LAUNCHPAD_DOCKER_TESTS not set; skipping Docker integration test")
	}
	c, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return New(c), c
}

func request() runtime.DeployRequest {
	return runtime.DeployRequest{
		JobID: uuid.NewString(), ApplicationID: uuid.NewString(), ReleaseID: uuid.NewString(),
		ImageRef: testImage, ContainerPort: 80,
	}
}

func jobContainers(t *testing.T, c *client.Client, jobID string) int {
	t.Helper()
	list, err := c.ContainerList(context.Background(), client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("label", "launchpad.job_id="+jobID),
	})
	if err != nil {
		t.Fatal(err)
	}
	return len(list.Items)
}

func cleanup(t *testing.T, c *client.Client, name string) {
	t.Cleanup(func() {
		c.ContainerRemove(context.Background(), name, client.ContainerRemoveOptions{Force: true})
	})
}

func TestDeployAndInspect(t *testing.T) {
	rt, c := newRuntime(t)
	req := request()
	cleanup(t, c, ContainerName(req.JobID))
	ctx := context.Background()

	inst, err := rt.Deploy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	st, err := rt.Inspect(ctx, inst.ID)
	if err != nil || !st.Running {
		t.Fatalf("inspect: %+v %v", st, err)
	}
}

// Retrying a job whose container is already running adopts it.
func TestRetryAdoptsRunningContainer(t *testing.T) {
	rt, c := newRuntime(t)
	req := request()
	cleanup(t, c, ContainerName(req.JobID))
	ctx := context.Background()

	first, err := rt.Deploy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := rt.Deploy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("retry created a new container: %s vs %s", first.ID, second.ID)
	}
	if n := jobContainers(t, c, req.JobID); n != 1 {
		t.Fatalf("%d containers for one job", n)
	}
}

// Retrying a job whose container died replaces it, keeping one per job.
func TestRetryReplacesDeadContainer(t *testing.T) {
	rt, c := newRuntime(t)
	req := request()
	cleanup(t, c, ContainerName(req.JobID))
	ctx := context.Background()

	first, err := rt.Deploy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	timeout := 0
	if _, err := c.ContainerStop(ctx, first.ID, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
		t.Fatal(err)
	}

	second, err := rt.Deploy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID == first.ID {
		t.Fatal("dead container was adopted")
	}
	if st, _ := rt.Inspect(ctx, second.ID); !st.Running {
		t.Fatal("replacement not running")
	}
	if n := jobContainers(t, c, req.JobID); n != 1 {
		t.Fatalf("%d containers for one job", n)
	}
}

// A container with the job's name but another job's label is never adopted.
func TestRefusesForeignContainer(t *testing.T) {
	rt, c := newRuntime(t)
	req := request()
	name := ContainerName(req.JobID)
	cleanup(t, c, name)
	ctx := context.Background()

	if _, err := c.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   name,
		Config: &container.Config{Image: testImage, Labels: map[string]string{"launchpad.job_id": "someone-else"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Deploy(ctx, req); err == nil {
		t.Fatal("deployed over a foreign container")
	}
}

func TestDeployValidation(t *testing.T) {
	rt := New(nil) // validation fails before any Docker call
	bad := []runtime.DeployRequest{
		{JobID: "j", ContainerPort: 80},
		{ImageRef: "x", ContainerPort: 80},
		{JobID: "j", ImageRef: "x", ContainerPort: 0},
		{JobID: "j", ImageRef: "x", ContainerPort: 80, HostPort: 70000},
		{JobID: "j", ImageRef: "x", ContainerPort: 80, NetworkName: "n"},
		{JobID: "j", ImageRef: "x", ContainerPort: 80, NetworkName: "n", Hostname: "h", HostPort: 8080},
	}
	for i, req := range bad {
		if _, err := rt.Deploy(context.Background(), req); err == nil {
			t.Errorf("case %d accepted: %+v", i, req)
		}
	}
}
