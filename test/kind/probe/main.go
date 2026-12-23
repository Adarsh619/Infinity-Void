// Command probe is the client that the kind tests run inside a pod.
//
//	probe status <api key or ""> <url>...           prints one status code (or error) per URL
//	probe tcp <host:port>...                        prints "open" or "closed" per address
//	probe rls <host:port> <domain> <key> <value>    asks ratelimitd, prints its code
//	probe serve <certificate> <key>                 answers HTTPS on port 8443
//	probe load <requests per second> <url>          runs until /tmp/stop exists, prints "<ok> ok, <n> failed" and the first failures
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	commonv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3"
	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func main() {
	args := os.Args[2:]
	switch os.Args[1] {
	case "status":
		c := &http.Client{Timeout: 5 * time.Second}
		each(args[1:], func(url string) string { return status(c, args[0], url) })
	case "tcp":
		each(args, func(addr string) string {
			conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
			if err != nil {
				return "closed"
			}
			_ = conn.Close()
			return "open"
		})
	case "rls":
		fmt.Println(rls(args[0], args[1], args[2], args[3]))
	case "serve":
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
		fmt.Println(http.ListenAndServeTLS(":8443", args[0], args[1], h)) //nolint:gosec // a test server without timeouts
	case "load":
		rps, err := strconv.Atoi(args[0])
		if err != nil {
			panic(err)
		}
		load(rps, args[1])
	}
}

// each calls f for all items at once and prints the results in order.
func each(items []string, f func(string) string) {
	out := make([]string, len(items))
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Go(func() { out[i] = f(item) })
	}
	wg.Wait()
	for _, o := range out {
		fmt.Println(o)
	}
}

func status(c *http.Client, key, url string) string {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err.Error()
	}
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err.Error()
	}
	return strconv.Itoa(resp.StatusCode)
}

func rls(addr, domain, key, value string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err.Error()
	}
	defer func() { _ = conn.Close() }()
	resp, err := rlsv3.NewRateLimitServiceClient(conn).ShouldRateLimit(ctx, &rlsv3.RateLimitRequest{
		Domain: domain,
		Descriptors: []*commonv3.RateLimitDescriptor{{
			Entries: []*commonv3.RateLimitDescriptor_Entry{{Key: key, Value: value}},
		}},
	})
	if err != nil {
		return err.Error()
	}
	return resp.OverallCode.String()
}

// load sends every second request on a new connection and the others on kept ones: both must survive a rollout.
func load(rps int, url string) {
	kept := &http.Client{Timeout: 5 * time.Second}
	fresh := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		ok       int
		failures []string
	)
	tick := time.NewTicker(time.Second / time.Duration(rps))
	for i := 0; ; i++ {
		if _, err := os.Stat("/tmp/stop"); err == nil {
			break
		}
		<-tick.C
		c := kept
		if i%2 == 0 {
			c = fresh
		}
		wg.Go(func() {
			start := time.Now()
			s := status(c, "", url)
			mu.Lock()
			defer mu.Unlock()
			if s == "200" {
				ok++
			} else {
				failures = append(failures, start.Format(time.TimeOnly)+" "+s)
			}
		})
	}
	wg.Wait()
	fmt.Printf("%d ok, %d failed\n", ok, len(failures))
	for _, f := range failures[:min(5, len(failures))] {
		fmt.Println(f)
	}
}
