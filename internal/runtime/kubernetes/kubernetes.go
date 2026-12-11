package kubernetes

import (
	"context"
	"fmt"
	"io"
	"time"

	"launchpad/internal/runtime"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/propagation"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)


type KubernetesRuntime struct {
    client    kubernetes.Interface
    namespace string
}

var _ runtime.Runtime = (*KubernetesRuntime)(nil)

func New(
    kubeconfig string,
    contextName string,
    namespace string,
) (*KubernetesRuntime, error) {

    if namespace == "" {
        namespace = "launchpad"
    }

    if contextName == "" {
        return nil, fmt.Errorf(
            "kubernetes context must be explicitly specified",
        )
    }

    rules := clientcmd.NewDefaultClientConfigLoadingRules()

    if kubeconfig != "" {
        rules.ExplicitPath = kubeconfig
    }

    overrides := &clientcmd.ConfigOverrides{
        CurrentContext: contextName,
    }

    config, err := clientcmd.
        NewNonInteractiveDeferredLoadingClientConfig(
            rules,
            overrides,
        ).ClientConfig()

    if err != nil {
        return nil, fmt.Errorf(
            "load kubernetes configuration: %w", err,
        )
    }

    client, err := kubernetes.NewForConfig(config)

    if err != nil {
        return nil, fmt.Errorf(
            "create kubernetes client: %w", err,
        )
    }

    return &KubernetesRuntime{
        client:    client,
        namespace: namespace,
    }, nil
}

func (r *KubernetesRuntime) Ping(
    ctx context.Context,
) error {

    _, err := r.client.CoreV1().
        Namespaces().
        Get(ctx, r.namespace, metav1.GetOptions{})

    if err != nil {
        return fmt.Errorf(
            "access namespace %s: %w",
            r.namespace,
            err,
        )
    }

    return nil
}

func (r *KubernetesRuntime) Deploy (ctx context.Context, req runtime.DeployRequest) (runtime.Instance, error) {
	if err := r.buildDeployment(req); err != nil {
		return runtime.Instance{}, fmt.Errorf(
            "build deployment: %w", err,
        )
	}

	deployment, err := r.ensureDeployment(ctx, req)

	if err != nil {
		return runtime.Instance{}, fmt.Errorf(
            "ensure deployment: %w", err,
        )
	}

	_, err = r.ensureService(
        ctx,
        deployment,
        req.ContainerPort,
    )

    if err != nil {
        return runtime.Instance{}, fmt.Errorf(
            "ensure service: %w", err,
        )
    }

    if err := r.waitForReady(
        ctx,
        deployment.Name,
    ); err != nil {

        return runtime.Instance{}, fmt.Errorf(
            "wait for deployment %s: %w",
            deployment.Name,
            err,
        )
    }

	if err := ctx.Err(); err != nil {
        return runtime.Instance{}, err
    }

    return runtime.Instance{
        ID: deployment.Name,
    }, nil
}

func (r *KubernetesRuntime) waitForReady (ctx context.Context, name string) error {

	return wait.PollUntilContextTimeout(
		ctx,
		2*time.Second,
		2*time.Minute,
		true,

		func(ctx context.Context) (bool, error) {
			deployment, err := r.client.AppsV1().Deployments(r.namespace).Get(ctx, name, metav1.GetOptions{})

			if err != nil {
				return false, nil
			}

			if deployment.DeletionTimestamp != nil {
                return false, fmt.Errorf(
                    "deployment is being deleted",
                )
            }

			if deployment.Status.ObservedGeneration < deployment.Generation {
				return false, nil
			}

			for _, condition := range deployment.Status.Conditions {
 				if condition.Type ==
                    appsv1.DeploymentProgressing &&
                    condition.Status == corev1.ConditionFalse &&
                    condition.Reason == "ProgressDeadlineExceeded" {

                    return false, fmt.Errorf(
                        "deployment failed: %s",
                        condition.Message,
                    )
                }
			}

			desired := int32(1)

			if deployment.Spec.Replicas != nil{
				desired = *deployment.Spec.Replicas
			}

			if desired == 0 {
				return false, fmt.Errorf(
                    "deployment has been scaled to zero",
                )
			}

			ready := deployment.Status.AvailableReplicas >= desired && deployment.Status.ReadyReplicas >= desired

			return ready, nil
		},
	)
}

func (r *KubernetesRuntime) getManagedDeployment (ctx context.Context, id string) (*appsv1.Deployment, error) {
	deployment, err := r.client.AppsV1().Deployments(r.namespace).Get(ctx, id, metav1.GetOptions{})

	if err != nil {
		return nil, err
	}

	jobID := deployment.Labels[jobIDLabel]

	parsed, parseErr := uuid.Parse(jobID)


    if parseErr != nil ||
        parsed.String() != jobID ||
        deployment.Labels[managedByLabel] != "launchpad" ||
        deploymentName(jobID) != id {

        return nil, fmt.Errorf(
            "deployment %s is not managed by launchpad",
            id,
        )
    }

    return deployment, nil
}

func (r *KubernetesRuntime) Inspect (ctx context.Context, id string) (runtime.InstanceStatus, error) {
	deployment, err := r.getManagedDeployment(ctx, id)

    if err != nil {
        return runtime.InstanceStatus{}, fmt.Errorf(
            "inspect deployment: %w", err,
        )
    }

	result := runtime.InstanceStatus{
		ID: id,
		Running: false,
		Status: "pending",
		ExitCode: -1,
	}

	desired := int32(1)

	if deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}

	switch {
		case deployment.DeletionTimestamp != nil:
        	result.Status = "terminating"

    	case deployment.Status.ObservedGeneration < deployment.Generation:
        	result.Status = "pending"

		case desired == 0:
			result.Status = "stopping"

			if deployment.Status.Replicas == 0 {
				result.Status = "stopped"
			}

		case deployment.Status.AvailableReplicas >= desired && deployment.Status.UpdatedReplicas >= desired:
			result.Running = true
			result.Status = "running"

		case deployment.Status.AvailableReplicas > 0:
			result.Status = "degraded"

		default:
			for _, condition := range deployment.Status.Conditions {
				if condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse && condition.Reason == "ProgressDeadLineExceeded" {
					result.Status = "failed"
				}
			}
	}

	return result, nil
}

func (r *KubernetesRuntime) Stop (ctx context.Context, id string) error {
	deployment, err := r.getManagedDeployment(ctx, id)

    if err != nil {
        return fmt.Errorf(
            "get deployment for stop: %w", err,
        )
    }

	deployments := r.client.AppsV1().Deployments(r.namespace)

	scale, err := deployments.GetScale(ctx, id, metav1.GetOptions{})

	if err != nil {
        return fmt.Errorf(
            "get deployment scale: %w", err,
        )
    }

	if scale.UID != deployment.UID {
		return fmt.Errorf(
            "deployment changed during stop operation",
        )
	}

	if scale.Spec.Replicas == 0 {
		return nil
	}

	scale.Spec.Replicas = 0

	_, err = deployments.UpdateScale(ctx, id, scale, metav1.UpdateOptions{})

	if err != nil {
		return fmt.Errorf(
            "scale deployment to zero: %w", err,
        )
	}

	return nil
}

func (r *KubernetesRuntime) Remove (ctx context.Context, id string) error {
	deployment, err := r.getManagedDeployment(ctx, id)

    if apierrors.IsNotFound(err) {
        return nil
    }

	if err != nil {
        return fmt.Errorf(
            "get deployment scale: %w", err,
        )
	}

	propagation := metav1.DeletePropagationForeground

	uid := deployment.UID

	err = r.client.AppsV1().Deployments(r.namespace).Delete(ctx, id, metav1.DeleteOptions{
		PropagationPolicy: &propagation,
		Preconditions: &metav1.Preconditions{
			UID: &uid,
		},
	})

    if err != nil && !apierrors.IsNotFound(err) {
        return fmt.Errorf(
            "remove deployment: %w", err,
        )
    }

    return nil
}

func (r *KubernetesRuntime) Logs (ctx context.Context, id string) (io.ReadCloser, error) {
	deployment, err := r.getManagedDeployment(ctx, id)

	if err != nil {
        return nil, fmt.Errorf(
            "get deployment for logs: %w", err,
        )
    }

	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)

	if err != nil {
        return nil, fmt.Errorf(
            "build pod selector: %w", err,
        )
    }

	ownershipSelector := labels.SelectorFromSet(labels.Set{
		managedByLabel: "launchpad",
		jobIDLabel: deployment.Labels[jobIDLabel],
	})

	selector = selector.Add(
        mustRequirements(ownershipSelector)...,
    )

	pods, err := r.client.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector.String(),
	})

    if err != nil {
        return nil, fmt.Errorf(
            "list deployment pods: %w", err,
        )
    }

	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}

		if pod.Status.Phase != corev1.PodRunning {
			continue
		}

		stream, err := r.client.CoreV1().Pods(r.namespace).GetLogs(
			pod.Name,
			&corev1.PodLogOptions{
				Container: "app",
				Follow: false,
			},
		).Stream(ctx)

		if err != nil {
            return nil, fmt.Errorf(
                "retrieve logs: %w", err,
            )
        }

        return stream, nil

	}

	return nil, fmt.Errorf(
        "no running pods found for deployment %s",
        id,
    )
}

func mustRequirements(selector labels.Selector,) labels.Requirements {
	requirements, _ := selector.Requirements()

	return requirements
}