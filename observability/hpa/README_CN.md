# 使用 Kubernetes HPA 自动扩缩 Dubbo-Go Provider

[English](README.md) | 中文

本示例演示如何在 Kubernetes 上按 RPC 负载自动扩缩 Dubbo-Go Triple Provider。
Horizontal Pod Autoscaler（HPA）把每个 Provider Pod 上的在途调用数维持在目标值附近。
Provider 导出以下指标：

| 指标 | 类型 | 用途 |
| --- | --- | --- |
| `dubbo_provider_requests_processing_total` | Gauge（名字带 `_total`，实际是 Gauge），标签包含 `interface` 和 `method` | 当前正在处理的调用数；按 Pod 求和后作为扩缩指标 |
| `dubbo_provider_requests_total` | Counter | 收到的调用总数，用来确认哪些 Pod 在接流量 |
| `dubbo_provider_requests_limit_total` | Counter | 被 `execute.limit` 拒绝的调用数；依赖 [apache/dubbo-go#3937](https://github.com/apache/dubbo-go/pull/3937)（尚在评审中） |

Provider（`go-server`）为每次调用加入可配置的处理耗时（默认 200 ms，`-delay` 或 `HPA_HANDLER_DELAY`），
让调用跨越多次 Prometheus 抓取。它在 `:9099/prometheus` 暴露 Prometheus exporter，在 `:22222` 暴露探针端点，
并支持可选的 `execute.limit`（`-execute-limit` 或 `HPA_EXECUTE_LIMIT`）。收到 SIGTERM 后由 Dubbo-Go 的优雅下线流程负责退出。
Client（`go-client`）提供用于 CI 的有限模式，以及持续施压、触发扩容的持续模式。

```
observability/hpa/
├── Dockerfile                     # 同时包含 /app/server 和 /app/client 的镜像
├── go-server/cmd/main.go          # Triple Provider
├── go-client/cmd/main.go          # 冒烟测试与压测客户端
└── deploy/
    ├── 00-namespace.yaml          # 命名空间 dubbo-hpa
    ├── 10-provider.yaml           # Deployment、ClusterIP Service、Headless Service
    ├── 20-prometheus.yaml         # 抓取 Provider Pod 的 Prometheus
    ├── 30-prometheus-adapter.yaml # Prometheus Adapter v0.12.0 与自定义指标规则
    ├── 40-hpa.yaml                # HorizontalPodAutoscaler
    └── jobs/load-generator.yaml   # 持续压测，按需执行
```

## 本地运行冒烟测试

在仓库根目录执行，方式与 CI 相同：

```bash
./integrate_test.sh observability/hpa
```

也可以先运行 `go run ./observability/hpa/go-server/cmd`，再在另一个终端运行
`go run ./observability/hpa/go-client/cmd`。客户端以 4 路并发、每路 5 次发起调用，所有调用都须成功。
调用期间客户端采样 `/prometheus`，结束后针对 `greet.GreetService/Greet` 校验：
`dubbo_provider_requests_processing_total` 曾大于 0 且已回到 0，`dubbo_provider_requests_total` 计入了全部调用。
任一校验失败，客户端以非零状态码退出。

## 在 kind 上运行

需要 Docker、[kind](https://kind.sigs.k8s.io/) 和 `kubectl`，以下命令都在仓库根目录执行。
在 minikube 上用 `minikube image load` 替换 `kind load`，步骤应当同样适用。

### 1. 创建集群，构建并加载镜像

```bash
kind create cluster --name dubbo-hpa
docker build -f observability/hpa/Dockerfile -t dubbo-go-hpa:latest .
kind load docker-image dubbo-go-hpa:latest --name dubbo-hpa
```

访问 Go 模块代理较慢时，可以给 `docker build` 加上 `--build-arg GOPROXY=https://goproxy.cn,direct`。

### 2. 部署清单

```bash
kubectl apply -f observability/hpa/deploy/
kubectl -n dubbo-hpa rollout status deploy --timeout=180s
kubectl wait --for=condition=Available apiservice/v1beta1.custom.metrics.k8s.io --timeout=180s
```

`kubectl apply -f` 作用于目录时只处理当前层级，压测 Job 留到后面单独部署。

### 3. 检查自定义指标

```bash
kubectl get --raw "/apis/custom.metrics.k8s.io/v1beta1/namespaces/dubbo-hpa/pods/*/dubbo_inflight_requests"
kubectl -n dubbo-hpa get hpa
```

Provider Pod 在第一次调用之前就会报告 `"value": "0"`（原因见[首次调用前的 Pod](#首次调用前的-pod)）。
Adapter 刚启动时，HPA 可能在几分钟内显示 `<unknown>/5`，`kubectl -n dubbo-hpa describe hpa`
中会出现 `no known available metric versions found`，等控制器识别到新注册的 API 后即恢复。
看到 `0/5` 后再开始压测。

### 4. 开始压测并观察 HPA

在第二个终端运行 `kubectl -n dubbo-hpa get hpa -w`，然后启动 16 路并发调用，持续 4 分钟：

```bash
kubectl apply -f observability/hpa/deploy/jobs/load-generator.yaml
```

TARGETS 升到 `16/5` 左右，HPA 把 Provider 从 1 个副本扩到 4 个（16 个在途调用 ÷ 每个 Pod 5 个，向上取整），
随后 TARGETS 保持在 `4/5` 附近。各 Pod 的采样时刻彼此错开，Dubbo-Go 又按随机策略分发调用，
读数会有波动，偶尔一次偏高的读数会让 HPA 再补充第 5 个副本。

### 5. 确认新 Pod 在接收调用

```bash
kubectl -n dubbo-hpa port-forward svc/prometheus 9090:9090 &
curl -s http://127.0.0.1:9090/api/v1/query \
  --data-urlencode 'query=sum by (pod) (increase(dubbo_provider_requests_total{interface="greet.GreetService"}[1m]))'
```

所有 Provider Pod，包括扩容新增的 Pod，处理的调用数都相近。Pod 集合每次变化时，压测客户端都会输出一行
`providers: ...`，可用 `kubectl -n dubbo-hpa logs job/dubbo-hpa-load | grep providers` 查看。

### 6. 观察缩容

Job 结束后，在途调用数降到 0。经过 60 秒的缩容稳定窗口，HPA 把 Provider 缩回 1 个副本。
被移除的 Pod 会执行 Dubbo-Go 的优雅下线流程，可用 `kubectl -n dubbo-hpa logs <pod> | grep GracefulShutdown` 查看。
如需再次压测，先删除已完成的 Job：`kubectl -n dubbo-hpa delete job dubbo-hpa-load`。

### 7. 清理

```bash
kind delete cluster --name dubbo-hpa
```

## 自定义指标的构造方式

Prometheus 抓取所有带 `prometheus.io/scrape: "true"` 注解的 Provider Pod，并附加 `namespace` 和 `pod` 标签，
Prometheus Adapter 依靠这两个标签把指标映射到 Kubernetes 对象。
`30-prometheus-adapter.yaml` 中的规则为每个 Pod 暴露 `dubbo_inflight_requests`：

```promql
sum by (namespace, pod) (dubbo_provider_requests_processing_total{interface!="grpc.health.v1.Health"})
or
sum by (namespace, pod) ((up{job="dubbo-provider"} == 1) * 0)
```

HPA 以 `Pods` 类型、`target.type: AverageValue` 使用该指标，让所有 Provider Pod 的平均值保持在目标值附近。

规则排除了 `grpc.health.v1.Health` 服务：每个已连接的 Dubbo-Go Consumer 都会对每个 Provider 保持一条
`Health/Watch` 流，用于感知优雅下线。把这些流算进去，扩缩依据就从负载变成了连接数。

### 首次调用前的 Pod

`dubbo_provider_requests_processing_total` 在 Pod 处理完第一次调用后出现。HPA 判断缩容时，
把缺少指标的 Pod 视为占用了目标值的 100%，于是这类空闲 Pod 会把副本数撑在高位。
规则以每个被抓取的 Pod 都有的 `up` 作为发现依据，第二个分支为抓取成功、但还在等待首次调用的 Pod 返回 0。
最近一次抓取失败（`up == 0`）的 Pod 拿到空值，HPA 对它按保守规则处理，避免把它当作空闲 Pod。

`dubbo_provider_triple_streams_active` 目前位于 Dubbo-Go develop 分支，尚待发布。
它同样统计 `Health/Watch` 流（每个已连接的 Consumer 一条），因此替换求和后的 processing 指标时需要另行处理。

## HPA 与 `execute.limit` 配合

`execute.limit` 限制每个 Provider 的在途调用数，超出部分直接拒绝。Pod 的在途调用数最多等于上限，
所以 HPA 目标值必须低于上限，平均值才有机会超过目标。建议把目标值设为上限的 60%～70%，
让 HPA 在现有 Pod 开始拒绝请求之前补充副本。所有 Pod 使用同一个上限时，按每个 Pod 的在途调用数扩缩，
与按“在途调用数 ÷ 上限”扩缩得到的副本数相同，现有指标已经足够。

动手试一试：在 `10-provider.yaml` 中取消 `HPA_EXECUTE_LIMIT` 的注释（例如 `"8"`），
`40-hpa.yaml` 中的 `averageValue: "5"` 保持原样。该上限只作用于 `GreetService`，内置健康检查服务照常工作。
此时每个 Pod 最多报告 8，扩容会分步进行（1、2、3、4 个副本）。

使用包含 [apache/dubbo-go#3937](https://github.com/apache/dubbo-go/pull/3937) 的版本时，可以对照副本数观察拒绝速率，
新 Pod 开始接流量后，该速率应回落到 0：

```promql
sum by (pod) (rate(dubbo_provider_requests_limit_total[1m]))
```

在当前已发布的版本中，这条序列尚待加入，被拒绝的调用在 Triple 客户端表现为 Internal 错误
`marshal message: []interface {} doesn't implement proto.Message`。
Dubbo-Go develop 分支已通过 [apache/dubbo-go#3882](https://github.com/apache/dubbo-go/pull/3882) 修复该问题，修复将随下一个版本发布。

## 把负载分摊到新 Pod

Triple 基于 HTTP/2，Consumer 与 Provider 之间保持长连接。经过 ClusterIP Service 时，kube-proxy 在建立连接时选定 Pod，
调用从此留在当时已存在的 Pod 上。扩容新增的 Pod 只能从新建的连接接到调用，HPA 补充的副本也就难以分担旧 Pod 的压力。

因此压测客户端解析 Headless Service `dubbo-hpa-provider-headless`，它的 DNS 名称返回所有就绪 Pod 的 IP。
客户端每隔 `-refresh`（5 秒）重新解析一次，IP 集合有变化时，用全部 IP 构建一个 Dubbo-Go 客户端
（`tri://ip1:20000;tri://ip2:20000;...`），由 Dubbo-Go 在各 Pod 之间做负载均衡。
生产环境中，请让 Consumer 通过 Nacos、ZooKeeper 等服务发现找到 Provider（参见 `registry` 下的示例），效果相同。

想亲眼看到连接固定的现象，可以删除已完成的 Job，改用 ClusterIP Service 压测，再重复第 5 步：
HPA 照样扩容，新增的 Pod 却始终处于空闲状态。

```bash
sed 's#-resolve=dubbo-hpa-provider-headless#-addr=dubbo-hpa-provider#' \
  observability/hpa/deploy/jobs/load-generator.yaml | kubectl apply -f -
```

[KEDA](https://keda.sh) 的 Prometheus Scaler 也可以替代 Prometheus Adapter，本示例仅在此提及，相关配置与验证请参考 KEDA 文档。
