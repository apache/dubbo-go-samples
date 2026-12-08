# Autoscale a Dubbo-Go Provider with the Kubernetes HPA

English | [中文](README_CN.md)

This sample scales a Dubbo-Go Triple provider on Kubernetes by its RPC load. A
Horizontal Pod Autoscaler (HPA) keeps the number of calls in flight per
provider pod near a target. The provider exports these metrics:

| Metric | Type | Use |
| --- | --- | --- |
| `dubbo_provider_requests_processing_total` | gauge (despite the `_total` suffix), labels include `interface` and `method` | calls being handled right now; summed per pod, this is the scaling metric |
| `dubbo_provider_requests_total` | counter | calls received; shows which pods take traffic |
| `dubbo_provider_requests_limit_total` | counter | calls rejected by `execute.limit`; needs [apache/dubbo-go#3937](https://github.com/apache/dubbo-go/pull/3937) (open) |

The provider (`go-server`) adds a configurable delay to each call (200 ms by
default, `-delay` or `HPA_HANDLER_DELAY`), so calls stay in flight across
Prometheus scrapes. It exposes the Prometheus exporter on `:9099/prometheus`,
the probe endpoints on `:22222` and an optional `execute.limit` (`-execute-limit`
or `HPA_EXECUTE_LIMIT`). On SIGTERM it relies on Dubbo-Go's graceful shutdown.
The client (`go-client`) has a short finite mode for CI and a sustained mode
that drives a scale-out.

```
observability/hpa/
├── Dockerfile                     # one image with /app/server and /app/client
├── go-server/cmd/main.go          # Triple provider
├── go-client/cmd/main.go          # smoke test and load generator
└── deploy/
    ├── 00-namespace.yaml          # namespace dubbo-hpa
    ├── 10-provider.yaml           # Deployment, ClusterIP Service, headless Service
    ├── 20-prometheus.yaml         # Prometheus scraping the provider pods
    ├── 30-prometheus-adapter.yaml # Prometheus Adapter v0.12.0 and the custom metric rule
    ├── 40-hpa.yaml                # HorizontalPodAutoscaler
    └── jobs/load-generator.yaml   # sustained load, applied on demand
```

## Run the smoke test locally

From the repository root, the same way CI runs it:

```bash
./integrate_test.sh observability/hpa
```

Or start `go run ./observability/hpa/go-server/cmd` and, in another terminal,
`go run ./observability/hpa/go-client/cmd`. The client sends 4 x 5 concurrent
calls that must all succeed. It samples `/prometheus` while the calls run and
then checks, for `greet.GreetService/Greet`, that
`dubbo_provider_requests_processing_total` rose above 0 and is back to 0, and
that `dubbo_provider_requests_total` counts every call. It exits non-zero if a
check fails.

## Run on kind

You need Docker, [kind](https://kind.sigs.k8s.io/) and `kubectl`. Run the
commands from the repository root. The steps should also work on minikube with
`minikube image load` in place of `kind load`.

### 1. Create a cluster, build and load the image

```bash
kind create cluster --name dubbo-hpa
docker build -f observability/hpa/Dockerfile -t dubbo-go-hpa:latest .
kind load docker-image dubbo-go-hpa:latest --name dubbo-hpa
```

If the Go module proxy is slow from your network, add
`--build-arg GOPROXY=https://goproxy.cn,direct` to `docker build`.

### 2. Apply the manifests

```bash
kubectl apply -f observability/hpa/deploy/
kubectl -n dubbo-hpa rollout status deploy --timeout=180s
kubectl wait --for=condition=Available apiservice/v1beta1.custom.metrics.k8s.io --timeout=180s
```

`kubectl apply -f` on a directory skips subdirectories, so the load Job is
applied later.

### 3. Check the custom metric

```bash
kubectl get --raw "/apis/custom.metrics.k8s.io/v1beta1/namespaces/dubbo-hpa/pods/*/dubbo_inflight_requests"
kubectl -n dubbo-hpa get hpa
```

The provider pod reports `"value": "0"` before its first call (see
[A pod with no series yet](#a-pod-with-no-series-yet)). Right after the Adapter
starts, the HPA can show `<unknown>/5` for a few minutes, with
`no known available metric versions found` in `kubectl -n dubbo-hpa describe hpa`,
until the controller picks up the new API. Wait for `0/5` before starting the
load.

### 4. Start the load and watch the HPA

In a second terminal run `kubectl -n dubbo-hpa get hpa -w`, then start 16
concurrent callers for 4 minutes:

```bash
kubectl apply -f observability/hpa/deploy/jobs/load-generator.yaml
```

The target rises to about `16/5` and the HPA scales the provider from 1 to 4
replicas (16 calls in flight / 5 per pod, rounded up). The target then stays
near `4/5`. Readings jitter because each pod is sampled at a different moment
and Dubbo-Go balances calls randomly, so a high reading can add a fifth
replica.

### 5. Check that the new pods take calls

```bash
kubectl -n dubbo-hpa port-forward svc/prometheus 9090:9090 &
curl -s http://127.0.0.1:9090/api/v1/query \
  --data-urlencode 'query=sum by (pod) (increase(dubbo_provider_requests_total{interface="greet.GreetService"}[1m]))'
```

Every provider pod, including the ones added by the scale-out, shows a similar
number of calls. The load generator logs `providers: ...` each time the set of
pods changes: `kubectl -n dubbo-hpa logs job/dubbo-hpa-load | grep providers`.

### 6. Watch the scale-in

When the Job finishes, the calls in flight drop to 0. After the 60-second
scale-down stabilization window, the HPA scales the provider back to 1
replica. Each removed pod runs Dubbo-Go's graceful shutdown, visible with
`kubectl -n dubbo-hpa logs <pod> | grep GracefulShutdown`. To run the load
again, delete the finished Job first:
`kubectl -n dubbo-hpa delete job dubbo-hpa-load`.

### 7. Clean up

```bash
kind delete cluster --name dubbo-hpa
```

## How the custom metric is built

Prometheus scrapes every provider pod annotated with
`prometheus.io/scrape: "true"` and attaches the `namespace` and `pod` labels,
which the Prometheus Adapter maps to Kubernetes objects. The Adapter rule in
`30-prometheus-adapter.yaml` exposes `dubbo_inflight_requests` per pod:

```promql
sum by (namespace, pod) (dubbo_provider_requests_processing_total{interface!="grpc.health.v1.Health"})
or
sum by (namespace, pod) ((up{job="dubbo-provider"} == 1) * 0)
```

The HPA uses it as a `Pods` metric with `target.type: AverageValue`, so it
keeps the average over the provider pods near the target.

The `grpc.health.v1.Health` service is excluded because every connected
Dubbo-Go consumer keeps one `Health/Watch` stream open per provider to learn
about graceful shutdown. Counting those streams would scale on connections
instead of load.

### A pod with no series yet

`dubbo_provider_requests_processing_total` appears after a pod has served its
first call. When the HPA considers a scale-down, it counts a pod without a
value as using 100% of the target, so idle pods without the series would hold
the replica count up. The rule is discovered from `up`, which every scraped pod
has, and the second branch returns 0 for a scraped pod with no processing
series yet. A pod whose last scrape failed (`up == 0`) gets no value, so the
HPA treats it conservatively instead of reading it as idle.

`dubbo_provider_triple_streams_active` is on Dubbo-Go develop and not released
yet. It counts the `Health/Watch` streams too (one per connected consumer), so
it is not a drop-in replacement for the summed processing gauge.

## Pairing the HPA with `execute.limit`

`execute.limit` caps the calls in flight per provider and rejects the rest. A
pod's in-flight count stays at or below its limit, so the HPA target must sit
below the limit to ever be exceeded. Set it to about 60-70% of the limit: the
HPA then adds pods before the existing ones start rejecting calls. When all
pods share one limit, scaling on calls in flight per pod gives the same replica
count as scaling on calls in flight divided by the limit, so the existing
metric is enough.

To try it, uncomment `HPA_EXECUTE_LIMIT` in `10-provider.yaml` (for example
`"8"`) and keep `averageValue: "5"` in `40-hpa.yaml`. The limit applies to
`GreetService` only, so the built-in health service keeps working. Scaling then
proceeds in steps (1, 2, 3, 4 replicas), because each pod reports at most 8.

With [apache/dubbo-go#3937](https://github.com/apache/dubbo-go/pull/3937),
watch the rejections next to the replica count. The rate should fall to 0 once
the new pods take traffic:

```promql
sum by (pod) (rate(dubbo_provider_requests_limit_total[1m]))
```

On current releases this series is absent, and rejected calls reach Triple
clients as an Internal error,
`marshal message: []interface {} doesn't implement proto.Message`, instead of a
limit error. The error is fixed on Dubbo-Go develop by
[apache/dubbo-go#3882](https://github.com/apache/dubbo-go/pull/3882), which is
merged and not released yet.

## Spreading the load to new pods

Triple runs over HTTP/2, and a consumer keeps its connection open. Through a
ClusterIP Service, kube-proxy picks a pod when a connection is opened, so the
calls stay on the pods that existed at that time. Pods added by a scale-out
receive calls only from new connections, and the HPA adds replicas that do not
relieve the old pods.

The load generator therefore resolves the headless Service
`dubbo-hpa-provider-headless`, whose DNS name returns the IP of every ready
pod. Every `-refresh` (5 seconds) it looks the name up again and, when the set
of IPs has changed, builds one Dubbo-Go client over all of them
(`tri://ip1:20000;tri://ip2:20000;...`). Dubbo-Go then balances the calls
across the pods. In production, let consumers find providers through service
discovery, such as Nacos or ZooKeeper (see the `registry` samples), which has
the same effect.

To see the pinning, delete the finished Job, run the load against the
ClusterIP Service instead and repeat step 5: the HPA still scales out, but the
new pods serve no calls.

```bash
sed 's#-resolve=dubbo-hpa-provider-headless#-addr=dubbo-hpa-provider#' \
  observability/hpa/deploy/jobs/load-generator.yaml | kubectl apply -f -
```

[KEDA](https://keda.sh) with its Prometheus scaler is an alternative to the
Prometheus Adapter; this sample does not include or test it.
