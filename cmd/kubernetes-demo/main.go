package main

import (
    "context"
    "flag"
    "fmt"
    "io"
    "log"
    "os"
    "time"

    "launchpad/internal/runtime"
    "launchpad/internal/runtime/kubernetes"
)

func main() {
    if err := run(); err != nil {
        log.Fatal(err)
    }
}

func run() error {

    action := flag.String(
        "action",
        "deploy",
        "deploy, inspect, stop, remove, or logs",
    )

    jobID := flag.String(
        "job",
        "11111111-1111-4111-8111-111111111111",
        "deployment job UUID",
    )

    image := flag.String(
        "image",
        "nginx:alpine",
        "container image",
    )

    port := flag.Int(
        "port",
        80,
        "application container port",
    )

    timeout := flag.Duration(
        "timeout",
        3*time.Minute,
        "operation timeout",
    )

    flag.Parse()

    ctx, cancel := context.WithTimeout(
        context.Background(),
        *timeout,
    )
    defer cancel()

    rt, err := kubernetes.New(
        "",
        "kind-launchpad",
        "launchpad",
    )

    if err != nil {
        return err
    }

    if err := rt.Ping(ctx); err != nil {
        return err
    }

    id := "lp-" + *jobID

    switch *action {

    case "deploy":

        req := runtime.DeployRequest{
            JobID: *jobID,

            ApplicationID:
                "22222222-2222-4222-8222-222222222222",

            ReleaseID:
                "33333333-3333-4333-8333-333333333333",

            ImageRef:      *image,
            ContainerPort: *port,
        }

        start := time.Now()

        instance, err := rt.Deploy(ctx, req)

        if err != nil {
            return err
        }

        fmt.Printf(
            "Deployment ready: %s\n",
            instance.ID,
        )

        fmt.Printf(
            "Duration: %s\n",
            time.Since(start),
        )

    case "inspect":

        status, err := rt.Inspect(ctx, id)

        if err != nil {
            return err
        }

        fmt.Printf("Status: %+v\n", status)

    case "stop":
        return rt.Stop(ctx, id)

    case "remove":
        return rt.Remove(ctx, id)

    case "logs":

        stream, err := rt.Logs(ctx, id)

        if err != nil {
            return err
        }

        defer stream.Close()

        _, err = io.Copy(os.Stdout, stream)

        return err

    default:
        return fmt.Errorf(
            "unsupported action: %s",
            *action,
        )
    }

    return nil
}
