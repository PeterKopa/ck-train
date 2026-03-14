Start with the Namespace and the Deployment.

A helpful order:
- check or create the Namespace
- create a Deployment with 3 replicas
- explicitly set the container name to `web`

For quick iteration, `kubectl create deployment` combined with `kubectl set` or a short YAML manifest is usually the fastest approach.
