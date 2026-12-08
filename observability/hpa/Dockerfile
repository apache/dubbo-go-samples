#
# Licensed to the Apache Software Foundation (ASF) under one or more
# contributor license agreements.  See the NOTICE file distributed with
# this work for additional information regarding copyright ownership.
# The ASF licenses this file to You under the Apache License, Version 2.0
# (the "License"); you may not use this file except in compliance with
# the License.  You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#

# Build from the repository root:
#   docker build -f observability/hpa/Dockerfile -t dubbo-go-hpa:latest .
# The image holds both binaries: /app/server (the provider, the default
# entrypoint) and /app/client (the load generator used by the Job).

FROM golang:1.25 AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ARG TARGETOS
ARG TARGETARCH
ENV GOPROXY=${GOPROXY} CGO_ENABLED=0
WORKDIR /src

COPY go.mod go.sum ./
COPY direct/proto ./direct/proto/
COPY observability/hpa ./observability/hpa/

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/server ./observability/hpa/go-server/cmd && \
    GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/client ./observability/hpa/go-client/cmd

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=builder /out/server /out/client /app/

EXPOSE 20000 9099 22222
ENTRYPOINT ["/app/server"]
