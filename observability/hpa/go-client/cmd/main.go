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
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

import (
	"dubbo.apache.org/dubbo-go/v3/client"
	_ "dubbo.apache.org/dubbo-go/v3/imports"

	"github.com/dubbogo/gost/log/logger"

	dto "github.com/prometheus/client_model/go"

	"github.com/prometheus/common/expfmt"
)

import (
	greet "github.com/apache/dubbo-go-samples/direct/proto"
)

const (
	modeFinite    = "finite"
	modeSustained = "sustained"

	processingMetric = "dubbo_provider_requests_processing_total"
	requestsMetric   = "dubbo_provider_requests_total"
)

var (
	mode        = flag.String("mode", modeFinite, "finite: a short smoke test that checks the provider metrics; sustained: keep calling to drive a scale-out")
	addr        = flag.String("addr", "127.0.0.1:20000", "provider address; one fixed endpoint, like a ClusterIP Service")
	resolve     = flag.String("resolve", "", "host:port of a headless Service; when set, every pod IP behind it is called and the list is refreshed every -refresh")
	refresh     = flag.Duration("refresh", 5*time.Second, "how often -resolve looks up the pod IPs again")
	concurrency = flag.Int("concurrency", 4, "number of concurrent callers")
	requests    = flag.Int("requests", 5, "finite mode: calls per caller")
	duration    = flag.Duration("duration", 5*time.Minute, "sustained mode: how long to keep calling")
	timeout     = flag.Duration("timeout", 5*time.Second, "per-call timeout")
	report      = flag.Duration("report-interval", 15*time.Second, "sustained mode: how often to log the call counts")
	metricsURL  = flag.String("metrics-url", "http://127.0.0.1:9099/prometheus", "finite mode: provider metrics endpoint to check")
)

// target holds the GreetService the callers use. With -resolve it is rebuilt
// as one dubbo-go client over all pod IPs whenever the set of IPs changes, and
// dubbo-go balances the calls across them.
type target struct {
	mu        sync.RWMutex
	svc       greet.GreetService
	providers string
}

func (t *target) get() greet.GreetService {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.svc
}

func (t *target) update(addrs []string) error {
	sort.Strings(addrs)
	providers := strings.Join(addrs, ",")
	t.mu.RLock()
	unchanged := providers == t.providers
	t.mu.RUnlock()
	if unchanged {
		return nil
	}
	svc, err := newGreetService(addrs)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.svc, t.providers = svc, providers
	t.mu.Unlock()
	logger.Infof("providers: %s", providers)
	return nil
}

// newGreetService builds one client over several direct URLs separated by
// ";"; dubbo-go creates an invoker per URL and load-balances across them.
func newGreetService(addrs []string) (greet.GreetService, error) {
	urls := make([]string, 0, len(addrs))
	for _, a := range addrs {
		urls = append(urls, "tri://"+a)
	}
	// No retries: a failed or rejected call is reported as it happened
	// instead of being sent again.
	cli, err := client.NewClient(
		client.WithClientURL(strings.Join(urls, ";")),
		client.WithClientRequestTimeout(*timeout),
		client.WithClientRetries(0),
	)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	svc, err := greet.NewGreetService(cli)
	if err != nil {
		return nil, fmt.Errorf("create greet service: %w", err)
	}
	return svc, nil
}

func resolveAddrs(ctx context.Context, hostPort string) ([]string, error) {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("no addresses")
	}
	addrs := make([]string, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, net.JoinHostPort(ip, port))
	}
	return addrs, nil
}

func main() {
	flag.Parse()
	if *concurrency <= 0 || *requests <= 0 {
		logger.Fatalf("-concurrency and -requests must be positive")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	t := &target{}
	if *resolve != "" {
		if err := refreshTarget(ctx, t); err != nil {
			logger.Fatalf("resolve %s: %v", *resolve, err)
		}
		go func() {
			ticker := time.NewTicker(*refresh)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := refreshTarget(ctx, t); err != nil {
						logger.Warnf("refresh %s: %v", *resolve, err)
					}
				}
			}
		}()
	} else {
		if err := waitTCPReady(*addr, 20*time.Second); err != nil {
			logger.Fatalf("provider is not ready: %v", err)
		}
		if err := t.update([]string{*addr}); err != nil {
			logger.Fatalf("%v", err)
		}
	}

	switch *mode {
	case modeFinite:
		if err := runFinite(ctx, t); err != nil {
			logger.Fatalf("hpa sample check failed: %v", err)
		}
		logger.Info("hpa sample checks passed")
	case modeSustained:
		runSustained(ctx, t)
	default:
		logger.Fatalf("unknown -mode %q, want %s or %s", *mode, modeFinite, modeSustained)
	}
}

func refreshTarget(ctx context.Context, t *target) error {
	addrs, err := resolveAddrs(ctx, *resolve)
	if err != nil {
		return err
	}
	return t.update(addrs)
}

// runFinite is the CI smoke test. It sends -concurrency x -requests calls that
// must all succeed, samples the provider metrics while the calls are in
// flight, and then checks the metrics an HPA would use.
func runFinite(ctx context.Context, t *target) error {
	total := *concurrency * *requests
	var failures atomic.Int64
	var maxInFlight atomic.Int64

	sampleCtx, stopSampling := context.WithCancel(ctx)
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			if families, err := fetchMetrics(sampleCtx, *metricsURL); err == nil {
				if v, ok := greetValue(families, processingMetric); ok && int64(v) > maxInFlight.Load() {
					maxInFlight.Store(int64(v))
				}
			}
			select {
			case <-sampleCtx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()

	var wg sync.WaitGroup
	for c := range *concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range *requests {
				name := fmt.Sprintf("caller-%d-%d", c, i)
				if err := call(ctx, t, name); err != nil {
					failures.Add(1)
					logger.Errorf("call %s failed: %v", name, err)
				}
			}
		}()
	}
	wg.Wait()
	stopSampling()
	<-sampled

	if n := failures.Load(); n > 0 {
		return fmt.Errorf("%d of %d calls failed", n, total)
	}
	logger.Infof("%d calls succeeded with %d concurrent callers", total, *concurrency)
	if maxInFlight.Load() < 1 {
		return fmt.Errorf("%s never rose above 0 while %d calls were in flight", processingMetric, *concurrency)
	}

	// The provider applies metric updates asynchronously, so the last
	// decrements can land shortly after the responses. Poll briefly.
	var inFlight, served float64
	var lastErr error
	for deadline := time.Now().Add(3 * time.Second); ; {
		inFlight, served, lastErr = readGreetMetrics(ctx)
		if lastErr == nil && inFlight == 0 && served >= float64(total) {
			break
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return lastErr
			}
			return fmt.Errorf("after all calls returned: %s = %v (want 0), %s = %v (want at least %d)",
				processingMetric, inFlight, requestsMetric, served, total)
		}
		time.Sleep(100 * time.Millisecond)
	}
	logger.Infof("metrics ok: %s peaked at %d and is back to 0, %s = %v",
		processingMetric, maxInFlight.Load(), requestsMetric, served)
	return nil
}

func readGreetMetrics(ctx context.Context) (inFlight, served float64, err error) {
	families, err := fetchMetrics(ctx, *metricsURL)
	if err != nil {
		return 0, 0, fmt.Errorf("fetch %s: %w", *metricsURL, err)
	}
	inFlight, ok := greetValue(families, processingMetric)
	if !ok {
		return 0, 0, fmt.Errorf("%s is missing for %s", processingMetric, greet.GreetServiceName)
	}
	served, ok = greetValue(families, requestsMetric)
	if !ok {
		return 0, 0, fmt.Errorf("%s is missing for %s", requestsMetric, greet.GreetServiceName)
	}
	return inFlight, served, nil
}

// runSustained keeps -concurrency callers busy for -duration. Which pods
// take the calls is visible in Prometheus (dubbo_provider_requests_total by
// pod).
func runSustained(ctx context.Context, t *target) {
	ctx, cancel := context.WithTimeout(ctx, *duration)
	defer cancel()

	logger.Infof("sustained load: %d callers for %s", *concurrency, *duration)
	var succeeded, failed atomic.Int64
	var wg sync.WaitGroup
	for c := range *concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ctx.Err() == nil; i++ {
				err := call(ctx, t, fmt.Sprintf("load-%d-%d", c, i))
				switch {
				case err == nil:
					succeeded.Add(1)
				case ctx.Err() == nil:
					failed.Add(1)
					// Back off on errors such as execute.limit rejections, so a
					// saturated provider is not flooded with retries.
					select {
					case <-ctx.Done():
					case <-time.After(100 * time.Millisecond):
					}
				}
			}
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	ticker := time.NewTicker(*report)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			logger.Infof("calls: ok=%d failed=%d", succeeded.Load(), failed.Load())
		case <-done:
			logger.Infof("sustained load finished: ok=%d failed=%d", succeeded.Load(), failed.Load())
			return
		}
	}
}

func call(ctx context.Context, t *target, name string) error {
	callCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	resp, err := t.get().Greet(callCtx, &greet.GreetRequest{Name: name})
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resp.GetGreeting(), "hello "+name) {
		return fmt.Errorf("unexpected greeting %q", resp.GetGreeting())
	}
	return nil
}

func fetchMetrics(ctx context.Context, url string) (map[string]*dto.MetricFamily, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metrics endpoint returned HTTP %d", resp.StatusCode)
	}
	// NewDecoder sets the name validation scheme itself; a zero-value
	// TextParser panics on newer prometheus/common.
	decoder := expfmt.NewDecoder(io.LimitReader(resp.Body, 8<<20), expfmt.NewFormat(expfmt.TypeTextPlain))
	families := make(map[string]*dto.MetricFamily)
	for {
		family := &dto.MetricFamily{}
		if err := decoder.Decode(family); err != nil {
			if errors.Is(err, io.EOF) {
				return families, nil
			}
			return nil, err
		}
		families[family.GetName()] = family
	}
}

// greetValue returns the value of the GreetService/Greet series of a gauge or
// counter family.
func greetValue(families map[string]*dto.MetricFamily, name string) (float64, bool) {
	for _, m := range families[name].GetMetric() {
		labels := make(map[string]string)
		for _, l := range m.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["interface"] != greet.GreetServiceName || labels["method"] != "Greet" {
			continue
		}
		switch {
		case m.GetGauge() != nil:
			return m.GetGauge().GetValue(), true
		case m.GetCounter() != nil:
			return m.GetCounter().GetValue(), true
		}
	}
	return 0, false
}

func waitTCPReady(address string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("tcp %s not ready within %s: %w", address, timeout, err)
		}
		time.Sleep(300 * time.Millisecond)
	}
}
