package kubernetes

import (
    "context"
    "fmt"
    "reflect"

    "launchpad/internal/runtime"

    "github.com/google/uuid"

    appsv1 "k8s.io/api/apps/v1"
    corev1 "k8s.io/api/core/v1"

    apierrors "k8s.io/apimachinery/pkg/api/errors"
    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
    "k8s.io/apimachinery/pkg/util/intstr"
)

const (
	managedByLabel = "app.kubernetes.io/managed-by"
	jobIDLabel = "launchpad.job-id"
	applicationLabel = "launchpad.application-id"
	releaseLabel = "launchpad.release-id"
)

func deploymentName(jobID string) string {
	return "lp-" + jobID
}

func validateRequest(req runtime.DeployRequest) error {
	ids := []string {
		req.JobID,
		req.ApplicationID,
		req.ReleaseID,
	}

	for _, id := range ids {
		parsed, err := uuid.Parse(id)

		if err != nil || parsed.String() != id {
			return fmt.Errorf(
				"valid canonical UUID: %q", id,
			)
		}
	}

	if req.ImageRef == "" {
		return fmt.Errorf("image reference is required")
	}

	if req.ContainerPort < 1 || req.ContainerPort > 65535 {
		return fmt.Errorf("invalid container port : %w", req.ContainerPort)
	}

	if req.HostPort != 0 {
		return fmt.Errorf("host port publishing is unsupported")
	}

	if req.NetworkName != "" || req.Hostname != "" {
		return fmt.Errorf("external routing not yet implemented for kubernetes")
	}

	return nil
}

func workloadLabels(req runtime.DeployRequest) map[string]string {
	return map[string]string {
		"app": deploymentName(req.JobID),
		managedByLabel: "launchpad",
		jobIDLabel: req.JobID,
		applicationLabel: req.ApplicationID,
		releaseLabel: req.ReleaseID,
	}
}

func (r *KubernetesRuntime) buildDeployment (req runtime.DeployRequest) *appsv1.Deployment {
	name := deploymentName(req.JobID)
	replicas := int32(1)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Namespace: r.namespace,
			Labels: workloadLabels(req),
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,

			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string {
					"app": name,
				},
			},

			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: workloadLabels(req),
				},

				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "app",
							Image: req.ImageRef,

							ImagePullPolicy: corev1.PullIfNotPresent,

							Ports: []corev1.ContainerPort {
								{
									ContainerPort: int32(req.ContainerPort),
									Protocol: corev1.ProtocolTCP,
								},
							},

							ReadinessProbe: &corev1.Probe{
                                ProbeHandler: corev1.ProbeHandler{
                                    TCPSocket: &corev1.TCPSocketAction{
                                        Port: intstr.FromInt(
                                            req.ContainerPort,
                                        ),
                                    },
                                },
                                PeriodSeconds:    2,
                                TimeoutSeconds:   1,
                                FailureThreshold: 3,
                            },
						},
					},
				},
			},
		},
	}
}

func validateDeployment(existing *appsv1.Deployment, desired *appsv1.Deployment,) error {
	if existing.DeletionTimestamp != nil {
        return fmt.Errorf(
            "deployment %s is being deleted",
            existing.Name,
        )
    }

    for key, value := range desired.Labels {
        if existing.Labels[key] != value {
            return fmt.Errorf(
                "deployment %s has conflicting label %s",
                existing.Name,
                key,
            )
        }

        if existing.Spec.Template.Labels[key] != value {
            return fmt.Errorf(
                "deployment %s has conflicting pod label %s",
                existing.Name,
                key,
            )
        }
    }

	if !reflect.DeepEqual(
		existing.Spec.Selector,
		desired.Spec.Selector,
	) {
		return fmt.Errorf("deployment %s has a conflicting selector", existing.Name)
	}

	containers := existing.Spec.Template.Spec.Containers

	if len(containers) != 1 {
        return fmt.Errorf(
            "deployment %s has unexpected containers",
            existing.Name,
        )
	}

	actual := containers[0]
	expected := desired.Spec.Template.Spec.Containers[0]

	if actual.Name != expected.Name ||
        actual.Image != expected.Image ||
        actual.ImagePullPolicy != expected.ImagePullPolicy ||
        !reflect.DeepEqual(actual.Ports, expected.Ports) {

        return fmt.Errorf(
            "deployment %s has conflicting container configuration",
            existing.Name,
        )
    }

	probe := actual.ReadinessProbe

    if probe == nil ||
        probe.TCPSocket == nil ||
        probe.TCPSocket.Port !=
            expected.ReadinessProbe.TCPSocket.Port {

        return fmt.Errorf(
            "deployment %s has a conflicting readiness probe",
            existing.Name,
        )
    }

	return nil
}

func (r *KubernetesRuntime) ensureDeployment(ctx context.Context, req runtime.DeployRequest) (*appsv1.Deployment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	desired := r.buildDeployment(req)

	deployments := r.client.AppsV1().Deployments(r.namespace)

	existing, err := deployments.Get(ctx, desired.Name, metav1.GetOptions{},)

	if err == nil {
 		if err := validateDeployment(
            existing,
            desired,
        ); err != nil {
            return nil, err
        }

        return existing, nil
	}

	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf(
			"get deployment: %w", err,
		)
	}

	created, err := deployments.Create(
		ctx,
		desired,
		metav1.CreateOptions{},
	)

	if apierrors.IsAlreadyExists(err) {

        existing, err = deployments.Get(
            ctx,
            desired.Name,
            metav1.GetOptions{},
        )

        if err != nil {
            return nil, fmt.Errorf(
                "get concurrently created deployment: %w",
                err,
            )
        }

        if err := validateDeployment(
            existing,
            desired,
        ); err != nil {
            return nil, err
        }

        return existing, nil
    }

    if err != nil {
        return nil, fmt.Errorf(
            "create deployment: %w", err,
        )
    }

    if err := validateDeployment(
        created,
        desired,
    ); err != nil {
        return nil, err
    }

    return created, nil

}

func (r *KubernetesRuntime) buildService (deployment *appsv1.Deployment, port int) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: deployment.Name,
			Namespace: r.namespace,
			Labels: deployment.Labels,

			OwnerReferences: []metav1.OwnerReference {
				{
					APIVersion: "apps/v1",
					Kind: "Deployment",
					Name: deployment.Name,
					UID: deployment.UID,
				},
			},
		},

		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{
					Port: int32(port),
					TargetPort: intstr.FromInt(port),
					Protocol: corev1.ProtocolTCP,
				},
			},
		},
	}
}

func validateService (existing *corev1.Service, desired *corev1.Service) error {
	if existing.DeletionTimestamp != nil {
        return fmt.Errorf(
            "service %s is being deleted",
            existing.Name,
        )
	}

	for key, value := range desired.Labels {
		if existing.Labels[key] != value {
			return fmt.Errorf(
                "service %s has conflicting label %s",
                existing.Name,
                key,
            )
		}
	}

	if existing.Spec.Type != corev1.ServiceTypeClusterIP ||
        existing.Spec.ClusterIP == "None" ||
        !reflect.DeepEqual(
            existing.Spec.Selector,
            desired.Spec.Selector,
        ) ||
        !reflect.DeepEqual(
            existing.Spec.Ports,
            desired.Spec.Ports,
        ) {

        return fmt.Errorf(
            "service %s has conflicting configuration",
            existing.Name,
        )
    }

	expectedOwner := desired.OwnerReferences[0]

	for _, owner := range existing.OwnerReferences {
		 if owner.UID == expectedOwner.UID &&
            owner.Name == expectedOwner.Name &&
            owner.Kind == expectedOwner.Kind &&
            owner.APIVersion == expectedOwner.APIVersion {

            return nil
        }
	}

    return fmt.Errorf(
        "service %s has conflicting ownership",
        existing.Name,
    )
}


func (r *KubernetesRuntime) ensureService(
    ctx context.Context,
    deployment *appsv1.Deployment,
    port int,
) (*corev1.Service, error) {

    if err := ctx.Err(); err != nil {
        return nil, err
    }

    desired := r.buildService(deployment, port)

    services := r.client.CoreV1().
        Services(r.namespace)

    existing, err := services.Get(
        ctx,
        desired.Name,
        metav1.GetOptions{},
    )

    if err == nil {

        if err := validateService(
            existing,
            desired,
        ); err != nil {
            return nil, err
        }

        return existing, nil
    }

    if !apierrors.IsNotFound(err) {
        return nil, fmt.Errorf(
            "get service: %w", err,
        )
    }

    created, err := services.Create(
        ctx,
        desired,
        metav1.CreateOptions{},
    )

    if apierrors.IsAlreadyExists(err) {

        existing, err = services.Get(
            ctx,
            desired.Name,
            metav1.GetOptions{},
        )

        if err != nil {
            return nil, fmt.Errorf(
                "get concurrently created service: %w",
                err,
            )
        }

        if err := validateService(
            existing,
            desired,
        ); err != nil {
            return nil, err
        }

        return existing, nil
    }

    if err != nil {
        return nil, fmt.Errorf(
            "create service: %w", err,
        )
    }

    if err := validateService(
        created,
        desired,
    ); err != nil {
        return nil, err
    }

    return created, nil
}
