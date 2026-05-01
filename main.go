// uid-nri-plugin is a containerd NRI plugin that injects deterministic uid/gid
// mappings into every container's OCI spec at creation time.
//
// It reads the available uid range from /proc/self/uid_map (set by the outer
// rootless podman on the HPC host) and maps all container uids 0-65535 into
// that pool via:
//
//	host_uid = base_uid + (container_uid % pool_size)
//
// This allows kubernetes workload containers using arbitrary uids to run within
// a 2048-slot HPC subuid allocation.
//
// The plugin is installed as a pre-started NRI plugin in /opt/nri/bin/ and
// runs automatically when containerd starts inside the usernetes_node container.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"

	"github.com/converged-computing/uid-nri-plugin/pkg/mapper"
)

const (
	pluginName = "uid-mapper"
	pluginIdx  = "00" // run before other plugins
)

type plugin struct {
	stub   stub.Stub
	mapper *mapper.Mapper
}

// Configure is called by NRI to set up the plugin.
// We subscribe only to CreateContainer — that's all we need.
func (p *plugin) Configure(_ context.Context, config, runtime, version string) (stub.EventMask, error) {
	log.Printf("[uid-nri] configured for runtime %s %s", runtime, version)
	return api.MustParseEventMask("CreateContainer"), nil
}

// CreateContainer is called before every container is created.
// We inject UIDMappings and GIDMappings into the Linux section of the OCI spec,
// which runc/crun will apply when setting up the container's user namespace.
func (p *plugin) CreateContainer(_ context.Context, pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	log.Printf("[uid-nri] injecting uid/gid mappings for container %s/%s",
		pod.GetName(), container.GetName())

	adjust := &api.ContainerAdjustment{}

	// Build the uid mappings covering the full 0-65535 range
	for _, m := range p.mapper.UIDMappings() {
		adjust.AddLinuxUIDMapping(m.ContainerID, m.HostID, m.Size)
	}
	for _, m := range p.mapper.GIDMappings() {
		adjust.AddLinuxGIDMapping(m.ContainerID, m.HostID, m.Size)
	}

	return adjust, nil, nil
}

func main() {
	// Read uid/gid pool from /proc/self/uid_map
	m, err := mapper.New()
	if err != nil {
		log.Fatalf("[uid-nri] failed to initialize uid mapper: %v", err)
	}

	p := &plugin{mapper: m}

	// Create the NRI stub — handles connection, registration, and event dispatch
	p.stub, err = stub.New(p,
		stub.WithPluginName(pluginName),
		stub.WithPluginIdx(pluginIdx),
	)
	if err != nil {
		log.Fatalf("[uid-nri] failed to create NRI stub: %v", err)
	}

	// Handle shutdown gracefully
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("[uid-nri] shutting down")
		p.stub.Stop()
	}()

	log.Printf("[uid-nri] starting — pool: base=%d size=%d",
		m.BaseUID(), m.PoolSize())

	if err := p.stub.Run(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "[uid-nri] plugin exited with error: %v\n", err)
		os.Exit(1)
	}
}
