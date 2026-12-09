/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"strconv"
	"time"
)

import (
	"dubbo.apache.org/dubbo-go/v3"
	_ "dubbo.apache.org/dubbo-go/v3/imports"
	"dubbo.apache.org/dubbo-go/v3/metrics"
	"dubbo.apache.org/dubbo-go/v3/protocol"
	"dubbo.apache.org/dubbo-go/v3/server"

	"github.com/dubbogo/gost/log/logger"
)

import (
	greet "github.com/apache/dubbo-go-samples/direct/proto"
)

const (
	triplePort  = 20000
	metricsPort = 9099
	metricsPath = "/prometheus"
	probePort   = 22222
)

var (
	delay = flag.Duration("delay", envDuration("HPA_HANDLER_DELAY", 200*time.Millisecond),
		"time each Greet call spends in the handler, so calls stay in flight across scrapes (env HPA_HANDLER_DELAY)")
	executeLimit = flag.Int("execute-limit", envInt("HPA_EXECUTE_LIMIT", 0),
		"execute.limit for GreetService, the maximum number of its calls in flight; 0 leaves it unset (env HPA_EXECUTE_LIMIT)")
)

type GreetServer struct {
	delay    time.Duration
	hostname string
}

func (s *GreetServer) Greet(ctx context.Context, req *greet.GreetRequest) (*greet.GreetResponse, error) {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &greet.GreetResponse{Greeting: "hello " + req.Name + " from " + s.hostname}, nil
}

func main() {
	flag.Parse()

	ins, err := dubbo.NewInstance(
		dubbo.WithName("dubbo-hpa-provider"),
		dubbo.WithMetrics(
			metrics.WithEnabled(),
			metrics.WithPrometheus(),
			metrics.WithPrometheusExporterEnabled(),
			metrics.WithPort(metricsPort),
			metrics.WithPath(metricsPath),
			metrics.WithProbeEnabled(),
			metrics.WithProbePort(probePort),
			metrics.WithProbeLivenessPath("/live"),
			metrics.WithProbeReadinessPath("/ready"),
			metrics.WithProbeStartupPath("/startup"),
			metrics.WithProbeUseInternalState(true),
		),
	)
	if err != nil {
		panic(err)
	}

	srv, err := ins.NewServer(
		server.WithServerProtocol(
			protocol.WithTriple(),
			protocol.WithPort(triplePort),
		),
	)
	if err != nil {
		panic(err)
	}

	// Set execute.limit on the business service only. A provider-level limit
	// would also apply to the built-in grpc.health.v1.Health service, whose
	// Watch streams stay open for as long as a consumer is connected.
	var serviceOpts []server.ServiceOption
	if *executeLimit > 0 {
		serviceOpts = append(serviceOpts, server.WithExecuteLimit(strconv.Itoa(*executeLimit)))
	}
	hostname, _ := os.Hostname()
	if err := greet.RegisterGreetServiceHandler(srv, &GreetServer{delay: *delay, hostname: hostname}, serviceOpts...); err != nil {
		panic(err)
	}

	logger.Infof("HPA sample provider started: triple=%d metrics=%d%s probe=%d delay=%s execute.limit=%s",
		triplePort, metricsPort, metricsPath, probePort, *delay, limitString(*executeLimit))
	// Serve blocks until dubbo-go's graceful shutdown, triggered by SIGTERM
	// during a scale-in, has finished: it reports not ready, notifies
	// consumers, waits for in-flight calls and then closes the protocols.
	if err := srv.Serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		panic(err)
	}
}

func limitString(limit int) string {
	if limit <= 0 {
		return "unset"
	}
	return strconv.Itoa(limit)
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		d, err := time.ParseDuration(value)
		if err != nil {
			panic("invalid " + key + ": " + err.Error())
		}
		return d
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if value := os.Getenv(key); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil {
			panic("invalid " + key + ": " + err.Error())
		}
		return n
	}
	return fallback
}
