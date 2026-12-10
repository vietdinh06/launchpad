
package kubernetes

import (
    "context"
    "fmt"

    "launchpad/internal/runtime"

    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
