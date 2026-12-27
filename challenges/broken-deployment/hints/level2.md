Bei `0/0` fordert das Deployment keinen Pod an. Kubernetes wartet also auf keinen Start.

Setze die gewünschte Anzahl in `spec.replicas` mit `kubectl scale` auf zwei. Beobachte anschließend den Rollout.

```sh
kubectl scale deployment/portal --replicas=2 -n exam-repair
kubectl rollout status deployment/portal -n exam-repair
```
