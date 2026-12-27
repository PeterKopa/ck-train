Vergleiche das Deployment mit den Pods, die es verwaltet.

```sh
kubectl get deployment portal -n exam-repair
kubectl get pods -l app=portal -n exam-repair
```

Die Spalte `READY` zeigt zwei Zahlen. Wie viele Pods sind bereit und wie viele fordert das Deployment an?
