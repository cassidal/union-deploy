// Package docker is a narrow, Unix-only adapter over the pinned official SDK.
package docker

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"go.opentelemetry.io/otel/trace/noop"
)

const OwnerLabel = "io.uniondeploy.owner"
const NepodLabel = "io.uniondeploy.nepod"
const GenerationLabel = "io.uniondeploy.generation"
const SpecLabel = "io.uniondeploy.spec"

var ErrUnavailable = errors.New("docker_unavailable")
var ErrIncompatible = errors.New("docker_api_incompatible")

type Engine interface {
	Inspect(context.Context, string) (*container.InspectResponse, error)
	List(context.Context, string, string) ([]string, error)
	Image(context.Context, string) (string, error)
	Pull(context.Context, string) error
	Create(context.Context, client.ContainerCreateOptions) error
	RestartPolicy(context.Context, string, container.RestartPolicy) error
	Stop(context.Context, string) error
	Remove(context.Context, string) error
	Start(context.Context, string) error
	Watch(context.Context, string, chan<- struct{})
	Close() error
}
type Client struct {
	sdk        *client.Client
	compatible atomic.Bool
}

func New(socket string) (*Client, error) {
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
		return nil, errors.New("Docker socket must be an absolute clean path")
	}
	// Do not inherit DOCKER_HOST, TLS, API overrides or telemetry exporters.
	sdk, err := client.New(client.WithHost("unix://"+socket), client.WithAPIVersionNegotiation(), client.WithTraceProvider(noop.NewTracerProvider()))
	if err != nil {
		return nil, ErrUnavailable
	}
	return &Client{sdk: sdk}, nil
}
func (c *Client) check(ctx context.Context) error {
	if c.compatible.Load() {
		return nil
	}
	// A stalled startup negotiation must not hold other workers or shutdown
	// behind an event stream's longer deadline.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	v, err := c.sdk.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return ErrUnavailable
	}
	parse := func(v string) int {
		major, minor, ok := strings.Cut(v, ".")
		n, err := strconv.Atoi(minor)
		if !ok || major != "1" || err != nil {
			return -1
		}
		return n
	}
	// Implemented endpoints are available from 1.44. SDK negotiation caps at
	// its compiled maximum (1.56); reject a server requiring a higher minimum.
	if v.Os != "linux" || parse(v.APIVersion) < 44 || parse(v.MinAPIVersion) > 56 {
		return ErrIncompatible
	}
	for _, component := range v.Components {
		if strings.Contains(strings.ToLower(component.Name), "podman") {
			return ErrIncompatible
		}
	}
	c.compatible.Store(true)
	return nil
}
func (c *Client) Close() error { return c.sdk.Close() }
func (c *Client) Inspect(ctx context.Context, id string) (*container.InspectResponse, error) {
	if err := c.check(ctx); err != nil {
		return nil, err
	}
	v, err := c.sdk.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	return &v.Container, nil
}
func (c *Client) List(ctx context.Context, owner, id string) ([]string, error) {
	if err := c.check(ctx); err != nil {
		return nil, err
	}
	v, err := c.sdk.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", OwnerLabel+"="+owner, NepodLabel+"="+id)})
	if err != nil {
		return nil, ErrUnavailable
	}
	out := []string{}
	for _, c := range v.Items {
		if c.Labels[OwnerLabel] == owner && c.Labels[NepodLabel] == id {
			out = append(out, c.ID)
		}
	}
	return out, nil
}
func (c *Client) Image(ctx context.Context, ref string) (string, error) {
	if err := c.check(ctx); err != nil {
		return "", err
	}
	v, err := c.sdk.ImageInspect(ctx, ref)
	if errdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", ErrUnavailable
	}
	return v.ID, nil
}
func (c *Client) Pull(ctx context.Context, ref string) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	stream, err := c.sdk.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		return ErrUnavailable
	}
	defer stream.Close()
	if err := stream.Wait(ctx); err != nil {
		return ErrUnavailable
	}
	return nil
}
func (c *Client) Create(ctx context.Context, options client.ContainerCreateOptions) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ContainerCreate(ctx, options)
	return safe(err)
}
func (c *Client) RestartPolicy(ctx context.Context, id string, p container.RestartPolicy) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ContainerUpdate(ctx, id, client.ContainerUpdateOptions{RestartPolicy: &p})
	return safe(err)
}
func (c *Client) Stop(ctx context.Context, id string) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	timeout := 15
	_, err := c.sdk.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeout})
	return safe(err)
}
func (c *Client) Remove(ctx context.Context, id string) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ContainerRemove(ctx, id, client.ContainerRemoveOptions{})
	return safe(err)
}
func (c *Client) Start(ctx context.Context, id string) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ContainerStart(ctx, id, client.ContainerStartOptions{})
	return safe(err)
}
func safe(err error) error {
	if err != nil {
		return ErrUnavailable
	}
	return nil
}
func (c *Client) Watch(ctx context.Context, owner string, wake chan<- struct{}) {
	for ctx.Err() == nil {
		// Bound stream lifetime as well as reconnect delay, so a broken event
		// connection never prevents periodic reconciliation or graceful shutdown.
		stream, cancel := context.WithTimeout(ctx, time.Minute)
		if c.check(stream) == nil {
			events := c.sdk.Events(stream, client.EventsListOptions{Filters: make(client.Filters).Add("type", "container").Add("label", OwnerLabel+"="+owner)})
		read:
			for {
				select {
				case <-stream.Done():
					break read
				case _, ok := <-events.Err:
					if !ok {
						break read
					}
					break read
				case _, ok := <-events.Messages:
					if !ok {
						break read
					}
					select {
					case wake <- struct{}{}:
					default:
					}
				}
			}
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// ProbeVault executes a fixed, bounded loopback HTTP check inside a network-none
// restore container. No shell, arbitrary command, stdout or secret leaves it.
func (c *Client) ProbeVault(ctx context.Context, id string) (bool, error) {
	if err := c.check(ctx); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	e, err := c.sdk.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: []string{"curl", "--noproxy", "*", "--fail", "--silent", "--max-time", "3", "--output", "/dev/null", "http://127.0.0.1:80/alive"}})
	if err != nil {
		return false, ErrUnavailable
	}
	if _, err = c.sdk.ExecStart(ctx, e.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return false, ErrUnavailable
	}
	for {
		v, err := c.sdk.ExecInspect(ctx, e.ID, client.ExecInspectOptions{})
		if err != nil {
			return false, ErrUnavailable
		}
		if !v.Running {
			return v.ExitCode == 0, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
