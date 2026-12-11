package kubernetes

import (
	"context"
	"testing"

	"launchpad/internal/runtime"

	appsv1 "k8s.io/api/apps/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func testRequest() runtime.DeployRequest {

	return runtime.DeployRequest{
		JobID: "11111111-1111-4111-8111-111111111111",

		ApplicationID: "22222222-2222-4222-8222-222222222222",

		ReleaseID: "33333333-3333-4333-8333-333333333333",

		ImageRef:      "nginx:alpine",
		ContainerPort: 80,
	}
}

func testRuntime() *KubernetesRuntime {

	return &KubernetesRuntime{
		client:    fake.NewSimpleClientset(),
		namespace: "launchpad",
	}
}

func TestEnsureDeploymentIdempotent(t *testing.T) {

	ctx := context.Background()
	r := testRuntime()
	req := testRequest()

	first, err := r.ensureDeployment(ctx, req)

	if err != nil {
		t.Fatal(err)
	}

	second, err := r.ensureDeployment(ctx, req)

	if err != nil {
		t.Fatal(err)
	}

	if first.Name != second.Name {
		t.Fatal("deployment name changed")
	}

	deployments, err := r.client.AppsV1().
		Deployments(r.namespace).
		List(ctx, metav1.ListOptions{})

	if err != nil {
		t.Fatal(err)
	}

	if len(deployments.Items) != 1 {
		t.Fatalf(
			"expected one deployment, got %d",
			len(deployments.Items),
		)
	}

	client := r.client.(*fake.Clientset)

	creates := 0

	for _, action := range client.Actions() {

		if action.GetVerb() == "create" &&
			action.GetResource().Resource == "deployments" {

			creates++
		}
	}

	if creates != 1 {
		t.Fatalf(
			"expected one create request, got %d",
			creates,
		)
	}
}

func TestEnsureDeploymentRejectsConflict(t *testing.T) {

	ctx := context.Background()
	r := testRuntime()
	req := testRequest()

	_, err := r.ensureDeployment(ctx, req)

	if err != nil {
		t.Fatal(err)
	}

	req.ImageRef = "httpd:alpine"

	_, err = r.ensureDeployment(ctx, req)

	if err == nil {
		t.Fatal("expected conflicting image error")
	}

	existing, err := r.client.AppsV1().
		Deployments(r.namespace).
		Get(
			ctx,
			deploymentName(req.JobID),
			metav1.GetOptions{},
		)

	if err != nil {
		t.Fatal(err)
	}

	image := existing.Spec.Template.Spec.
		Containers[0].Image

	if image != "nginx:alpine" {
		t.Fatal("existing deployment was modified")
	}
}

func TestEnsureServiceRecoversMissingService(t *testing.T) {

	ctx := context.Background()
	r := testRuntime()
	req := testRequest()

	deployment := r.buildDeployment(req)

	// Fake clients don't assign Kubernetes UIDs.
	deployment.UID = "test-deployment-uid"

	deployment, err := r.client.AppsV1().
		Deployments(r.namespace).
		Create(ctx, deployment, metav1.CreateOptions{})

	if err != nil {
		t.Fatal(err)
	}

	first, err := r.ensureService(
		ctx,
		deployment,
		req.ContainerPort,
	)

	if err != nil {
		t.Fatal(err)
	}

	if len(first.OwnerReferences) != 1 ||
		first.OwnerReferences[0].UID != deployment.UID {

		t.Fatal("incorrect service ownership")
	}

	err = r.client.CoreV1().
		Services(r.namespace).
		Delete(
			ctx,
			first.Name,
			metav1.DeleteOptions{},
		)

	if err != nil {
		t.Fatal(err)
	}

	second, err := r.ensureService(
		ctx,
		deployment,
		req.ContainerPort,
	)

	if err != nil {
		t.Fatal(err)
	}

	if second.Name != first.Name {
		t.Fatal("service name changed")
	}

	if second.Spec.Ports[0].Port != 80 {
		t.Fatal("incorrect service port")
	}

	services, err := r.client.CoreV1().
		Services(r.namespace).
		List(ctx, metav1.ListOptions{})

	if err != nil {
		t.Fatal(err)
	}

	if len(services.Items) != 1 {
		t.Fatal("unexpected number of services")
	}
}

func TestEnsureDeploymentAlreadyExistsRace(t *testing.T) {

	ctx := context.Background()
	r := testRuntime()
	req := testRequest()

	client := r.client.(*fake.Clientset)

	client.PrependReactor(
		"create",
		"deployments",

		func(action k8stesting.Action) (
			bool,
			k8sruntime.Object,
			error,
		) {

			create := action.(k8stesting.CreateAction)

			deployment := create.GetObject().(*appsv1.Deployment)

			deployment.UID = "concurrent-worker-uid"

			// Simulate another worker creating the resource.
			err := client.Tracker().Create(
				action.GetResource(),
				deployment.DeepCopy(),
				action.GetNamespace(),
			)

			if err != nil {
				return true, nil, err
			}

			return true, nil,
				apierrors.NewAlreadyExists(
					schema.GroupResource{
						Group:    "apps",
						Resource: "deployments",
					},
					deployment.Name,
				)
		},
	)

	deployment, err := r.ensureDeployment(ctx, req)

	if err != nil {
		t.Fatal(err)
	}

	if deployment.UID != "concurrent-worker-uid" {
		t.Fatal("concurrently created deployment not adopted")
	}
}

func TestDeployCancellationPreservesResources(t *testing.T) {

	ctx, cancel := context.WithCancel(
		context.Background(),
	)
	defer cancel()

	r := testRuntime()
	req := testRequest()

	client := r.client.(*fake.Clientset)

	client.PrependReactor(
		"create",
		"services",

		func(action k8stesting.Action) (
			bool,
			k8sruntime.Object,
			error,
		) {

			err := client.Tracker().Create(
				action.GetResource(),
				action.(k8stesting.CreateAction).
					GetObject().DeepCopyObject(),
				action.GetNamespace(),
			)

			if err != nil {
				return true, nil, err
			}

			// Simulate cancellation immediately after
			// Kubernetes creates the Service.
			cancel()

			return true, nil, context.Canceled
		},
	)

	_, err := r.Deploy(ctx, req)

	if err == nil {
		t.Fatal("expected cancelled deployment error")
	}

	name := deploymentName(req.JobID)

	_, err = r.client.AppsV1().
		Deployments(r.namespace).
		Get(
			context.Background(),
			name,
			metav1.GetOptions{},
		)

	if err != nil {
		t.Fatal("deployment was not preserved:", err)
	}

	_, err = r.client.CoreV1().
		Services(r.namespace).
		Get(
			context.Background(),
			name,
			metav1.GetOptions{},
		)

	if err != nil {
		t.Fatal("service was not preserved:", err)
	}
}
