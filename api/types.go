// Package api is the engine's API, compatible with a subset of the Docker
// Engine API (v1.47): what wctrd serves on a unix socket, and the client
// wctr speaks it with. Shapes follow the v1.47 OpenAPI document
// (see docs/REFERENCES.md); only the fields the engine fills are present.
//
// The client side (types, Client, stdcopy) imports neither the daemon nor
// wazero, so the wctr command builds for wasip1.
package api

import (
	"encoding/json"
	"errors"

	"github.com/go-wasmcontainers/engine/portmap"
)

// APIVersion is the version the server speaks; MinAPIVersion the oldest
// it accepts in a /vX.Y prefix.
const (
	APIVersion    = "1.47"
	MinAPIVersion = "1.24"
)

// ErrorResponse is the body of every error.
type ErrorResponse struct {
	Message string `json:"message"`
}

// SystemVersion is GET /version.
type SystemVersion struct {
	Platform      struct{ Name string } `json:"Platform"`
	Version       string                `json:"Version"`
	APIVersion    string                `json:"ApiVersion"`
	MinAPIVersion string                `json:"MinAPIVersion"`
	GitCommit     string                `json:"GitCommit"`
	GoVersion     string                `json:"GoVersion"`
	Os            string                `json:"Os"`
	Arch          string                `json:"Arch"`
	KernelVersion string                `json:"KernelVersion"`
	BuildTime     string                `json:"BuildTime,omitempty"`
}

// ImageSummary is one entry of GET /images/json.
type ImageSummary struct {
	ID          string            `json:"Id"`
	ParentID    string            `json:"ParentId"`
	RepoTags    []string          `json:"RepoTags"`
	RepoDigests []string          `json:"RepoDigests"`
	Created     int64             `json:"Created"`
	Size        int64             `json:"Size"`
	SharedSize  int64             `json:"SharedSize"`
	Labels      map[string]string `json:"Labels"`
	Containers  int64             `json:"Containers"`
}

// ImageInspect is GET /images/{name}/json (a subset).
type ImageInspect struct {
	ID           string           `json:"Id"`
	RepoTags     []string         `json:"RepoTags"`
	RepoDigests  []string         `json:"RepoDigests"`
	Created      string           `json:"Created"`
	Author       string           `json:"Author"`
	Architecture string           `json:"Architecture"`
	Os           string           `json:"Os"`
	Size         int64            `json:"Size"`
	Config       ImageConfig      `json:"Config"`
	RootFS       map[string]any   `json:"RootFS"`
	History      []ImageHistory   `json:"History,omitempty"`
	Metadata     map[string]any   `json:"Metadata,omitempty"`
	Descriptor   *json.RawMessage `json:"Descriptor,omitempty"`
}

// ImageConfig is an image's run configuration as Docker's API shows it
// (inspect Config) and takes it (the POST /commit body).
type ImageConfig struct {
	User         string              `json:"User,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Env          []string            `json:"Env,omitempty"`
	Cmd          StrSlice            `json:"Cmd,omitempty"`
	Entrypoint   StrSlice            `json:"Entrypoint,omitempty"`
	Volumes      map[string]struct{} `json:"Volumes,omitempty"`
	WorkingDir   string              `json:"WorkingDir,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
	StopSignal   string              `json:"StopSignal,omitempty"`
	ArgsEscaped  bool                `json:"ArgsEscaped,omitempty"`
	Shell        []string            `json:"Shell,omitempty"`
	OnBuild      []string            `json:"OnBuild,omitempty"`
	Healthcheck  *HealthConfig       `json:"Healthcheck,omitempty"`
}

// HealthConfig is a HEALTHCHECK (durations in nanoseconds).
type HealthConfig struct {
	Test          []string `json:"Test,omitempty"`
	Interval      int64    `json:"Interval,omitempty"`
	Timeout       int64    `json:"Timeout,omitempty"`
	StartPeriod   int64    `json:"StartPeriod,omitempty"`
	StartInterval int64    `json:"StartInterval,omitempty"`
	Retries       int      `json:"Retries,omitempty"`
}

// ImageHistory is one entry of an image's history.
type ImageHistory struct {
	Created    string `json:"created,omitempty"`
	CreatedBy  string `json:"created_by,omitempty"`
	Author     string `json:"author,omitempty"`
	Comment    string `json:"comment,omitempty"`
	EmptyLayer bool   `json:"empty_layer,omitempty"`
}

// CommitResponse is the reply to POST /commit.
type CommitResponse struct {
	ID string `json:"Id"`
}

// ImageDeleteResponseItem is one entry of DELETE /images/{name}.
type ImageDeleteResponseItem struct {
	Untagged string `json:"Untagged,omitempty"`
	Deleted  string `json:"Deleted,omitempty"`
}

// StrSlice accepts a JSON string or array of strings, as Docker's does
// for Cmd and Entrypoint; null stays nil ("use the image's").
type StrSlice []string

// UnmarshalJSON implements json.Unmarshaler.
func (s *StrSlice) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*s = nil
		return nil
	}
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*s = StrSlice{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("must be a string or an array of strings")
	}
	if many == nil {
		many = []string{}
	}
	*s = many
	return nil
}

// ContainerConfig is the create body's container part.
type ContainerConfig struct {
	Image      string            `json:"Image"`
	Cmd        StrSlice          `json:"Cmd"`
	Entrypoint StrSlice          `json:"Entrypoint"`
	Env        []string          `json:"Env"`
	WorkingDir string            `json:"WorkingDir"`
	Labels     map[string]string `json:"Labels"`
	// Tty gives the first process a terminal (run -t); OpenStdin a stdin
	// that attached clients write into (run -i); StdinOnce closes that
	// stdin when the first attached client's input ends. Attach* record
	// what `run` attaches (informational, as in Docker).
	Tty          bool `json:"Tty"`
	OpenStdin    bool `json:"OpenStdin"`
	StdinOnce    bool `json:"StdinOnce"`
	AttachStdin  bool `json:"AttachStdin"`
	AttachStdout bool `json:"AttachStdout"`
	AttachStderr bool `json:"AttachStderr"`
	// ExposedPorts are ports the container listens on ({"80/tcp": {}}):
	// published by PublishAllPorts, shown by inspect.
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	// Healthcheck overrides the image's health check (Test ["NONE"]
	// disables it); durations in nanoseconds, zero: the image's or the
	// default.
	Healthcheck *HealthConfig `json:"Healthcheck,omitempty"`
}

// RestartPolicy is Docker's HostConfig.RestartPolicy.
type RestartPolicy struct {
	Name              string `json:"Name"`
	MaximumRetryCount int    `json:"MaximumRetryCount"`
}

// HostConfig is the create body's host part (a subset).
type HostConfig struct {
	Memory     int64 `json:"Memory"`
	AutoRemove bool  `json:"AutoRemove"`
	// ConsoleSize is the terminal's first size, [height, width] (Tty).
	ConsoleSize []uint16 `json:"ConsoleSize,omitempty"`
	// PortBindings publishes container ports on the daemon's host
	// ("80/tcp": [{"HostIp": "", "HostPort": "8080"}]). An empty HostIp
	// is 127.0.0.1 here, not Docker's 0.0.0.0.
	PortBindings portmap.APIMap `json:"PortBindings,omitempty"`
	// PublishAllPorts gives every exposed port without a binding a host
	// port the system picks.
	PublishAllPorts bool `json:"PublishAllPorts,omitempty"`
	// RestartPolicy restarts the container when it exits: Name "no",
	// "always", "unless-stopped" or "on-failure" (MaximumRetryCount
	// bounding the last; 0: no bound).
	RestartPolicy *RestartPolicy `json:"RestartPolicy,omitempty"`
	// Binds are "VOLUME:/path[:ro|:rw]"; named volumes only.
	Binds []string `json:"Binds,omitempty"`
	// NetworkMode is the network to join ("default", "none", a name).
	NetworkMode string `json:"NetworkMode,omitempty"`
	// DeviceRequests asks for devices (run --gpu: one request with the
	// capability "gpu").
	DeviceRequests []DeviceRequest `json:"DeviceRequests,omitempty"`
}

// DeviceRequest is Docker's request for devices from a device driver.
// Capabilities is an OR list of AND lists ([["gpu"]]).
type DeviceRequest struct {
	Driver       string            `json:"Driver,omitempty"`
	Count        int               `json:"Count,omitempty"`
	DeviceIDs    []string          `json:"DeviceIDs,omitempty"`
	Capabilities [][]string        `json:"Capabilities,omitempty"`
	Options      map[string]string `json:"Options,omitempty"`
}

// Network is Docker's network object (GET /networks), a subset.
type Network struct {
	Name       string                     `json:"Name"`
	ID         string                     `json:"Id"`
	Created    string                     `json:"Created"`
	Scope      string                     `json:"Scope"`
	Driver     string                     `json:"Driver"`
	EnableIPv6 bool                       `json:"EnableIPv6"`
	IPAM       NetworkIPAM                `json:"IPAM"`
	Internal   bool                       `json:"Internal"`
	Attachable bool                       `json:"Attachable"`
	Containers map[string]NetworkEndpoint `json:"Containers"`
	Options    map[string]string          `json:"Options"`
	Labels     map[string]string          `json:"Labels"`
	// Egress is the engine's own extension (Docker has none): the network's
	// way out of the engine, read-only. Absent from a Docker daemon's reply.
	Egress NetworkEgress `json:"Egress"`
}

// NetworkEgress is a network's way out of the engine. Policy is "none",
// "internal", "gateway" or "unknown" (the driver says nothing, or something
// this engine does not know: treated as able to leave). Gateway is present
// only for "gateway". Allowlist is exact host names on port 443/TCP; nothing
// else is carried, so nothing else is listed. No token, no payload.
//
// Reason, EgressGateway.Operator and EgressDenial.Reason are UNTRUSTED TEXT
// from the relay and its operator: escape them for the medium they are drawn
// in. Homoglyphs and markup are not filtered.
type NetworkEgress struct {
	Policy    string         `json:"Policy"`
	Reason    string         `json:"Reason"`
	Gateway   *EgressGateway `json:"Gateway,omitempty"`
	Allowlist []EgressDest   `json:"Allowlist"`
	Limits    EgressLimits   `json:"Limits"`
	Counters  EgressCounters `json:"Counters"`
}

// EgressGateway is the party that carries a network's traffic out.
type EgressGateway struct {
	Kind     string `json:"Kind"`     // "relay"
	Origin   string `json:"Origin"`   // https://host[:port]; never a token
	Operator string `json:"Operator"` // the label the operator set
	State    string `json:"State"`    // "up" | "down"
	Logs     bool   `json:"Logs"`     // destinations are logged by the operator
}

// EgressDest is one allowlisted destination.
type EgressDest struct {
	Host string `json:"Host"`
	Port uint16 `json:"Port"`
}

// EgressLimits are the gateway's limits, as reported at join.
type EgressLimits struct {
	StreamsPerSession     uint32  `json:"StreamsPerSession"`
	ConnectsPerSecond     float64 `json:"ConnectsPerSecond"`
	ConnectBurst          uint32  `json:"ConnectBurst"`
	StreamsPerDestination uint32  `json:"StreamsPerDestination"`
	ClassBytesPerSecond   uint64  `json:"ClassBytesPerSecond"`
	SessionBytesPerDay    uint64  `json:"SessionBytesPerDay"`
	IdleSeconds           uint32  `json:"IdleSeconds"`
	LifetimeSeconds       uint32  `json:"LifetimeSeconds"`
	LookupsPerSecond      float64 `json:"LookupsPerSecond"`
}

// EgressCounters are the gateway's counters as of AsOf (RFC 3339; the relay
// sends them in its Welcome at join, there is no live feed; absent when the
// moment is not known). Limits are as of the same moment.
type EgressCounters struct {
	AsOf                 string        `json:"AsOf,omitempty"`
	Allowed              uint64        `json:"Allowed"`
	DeniedNotAllowlisted uint64        `json:"DeniedNotAllowlisted"`
	DeniedPrivateRange   uint64        `json:"DeniedPrivateRange"`
	DeniedTLSName        uint64        `json:"DeniedTLSName"`
	DeniedLimit          uint64        `json:"DeniedLimit"`
	DroppedUDP           uint64        `json:"DroppedUDP"`
	BytesUp              uint64        `json:"BytesUp"`
	BytesDown            uint64        `json:"BytesDown"`
	ActiveStreams        uint32        `json:"ActiveStreams"`
	LastDenied           *EgressDenial `json:"LastDenied,omitempty"`
}

// EgressDenial is the last thing the gateway refused; no payload. Host is a host
// name or an IP address, or "" when the gateway named none.
type EgressDenial struct {
	Host   string `json:"Host"`
	Reason string `json:"Reason"`
	Time   string `json:"Time,omitempty"` // RFC 3339; absent when the relay's time was not credible
}

// NetworkIPAM is a network's address management.
type NetworkIPAM struct {
	Driver string              `json:"Driver"`
	Config []map[string]string `json:"Config"`
}

// NetworkEndpoint is a container on a network.
type NetworkEndpoint struct {
	Name        string `json:"Name"`
	IPv4Address string `json:"IPv4Address"`
}

// NetworkCreateRequest is the body of POST /networks/create.
type NetworkCreateRequest struct {
	Name     string            `json:"Name"`
	Driver   string            `json:"Driver,omitempty"`
	Internal bool              `json:"Internal,omitempty"`
	Labels   map[string]string `json:"Labels,omitempty"`
	Options  map[string]string `json:"Options,omitempty"`
}

// NetworkCreateResponse is the reply to POST /networks/create.
type NetworkCreateResponse struct {
	ID      string `json:"Id"`
	Warning string `json:"Warning"`
}

// NetworkConnectRequest is the body of POST /networks/{id}/connect.
type NetworkConnectRequest struct {
	Container      string            `json:"Container"`
	EndpointConfig *EndpointSettings `json:"EndpointConfig,omitempty"`
}

// NetworkDisconnectRequest is the body of POST /networks/{id}/disconnect.
type NetworkDisconnectRequest struct {
	Container string `json:"Container"`
	Force     bool   `json:"Force,omitempty"`
}

// NetworkPruneResponse is POST /networks/prune.
type NetworkPruneResponse struct {
	NetworksDeleted []string `json:"NetworksDeleted"`
}

// ContainerPathStat is the base64 JSON of the X-Docker-Container-Path-Stat
// header (GET and HEAD /containers/{id}/archive).
type ContainerPathStat struct {
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Mode       uint32 `json:"mode"`
	Mtime      string `json:"mtime"`
	LinkTarget string `json:"linkTarget"`
}

// NetworkingConfig is the create body's networking part: the networks'
// endpoint settings by network name (only Aliases is read).
type NetworkingConfig struct {
	EndpointsConfig map[string]*EndpointSettings `json:"EndpointsConfig,omitempty"`
}

// MountPoint is one entry of an inspected container's Mounts.
type MountPoint struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	Driver      string `json:"Driver"`
	Mode        string `json:"Mode"`
	RW          bool   `json:"RW"`
}

// Volume is Docker's Volume object.
type Volume struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver"`
	Mountpoint string            `json:"Mountpoint"`
	CreatedAt  string            `json:"CreatedAt"`
	Labels     map[string]string `json:"Labels"`
	Scope      string            `json:"Scope"`
	Options    map[string]string `json:"Options"`
	UsageData  *VolumeUsage      `json:"UsageData,omitempty"`
}

// VolumeUsage is a volume's size and how many containers reference it
// (GET /system/df).
type VolumeUsage struct {
	Size     int64 `json:"Size"`
	RefCount int64 `json:"RefCount"`
}

// VolumeCreateOptions is the body of POST /volumes/create.
type VolumeCreateOptions struct {
	Name       string            `json:"Name"`
	Driver     string            `json:"Driver,omitempty"`
	DriverOpts map[string]string `json:"DriverOpts,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
}

// VolumeListResponse is GET /volumes.
type VolumeListResponse struct {
	Volumes  []Volume `json:"Volumes"`
	Warnings []string `json:"Warnings"`
}

// VolumePruneResponse is POST /volumes/prune.
type VolumePruneResponse struct {
	VolumesDeleted []string `json:"VolumesDeleted"`
	SpaceReclaimed int64    `json:"SpaceReclaimed"`
}

// ContainerCreateRequest is the body of POST /containers/create.
type ContainerCreateRequest struct {
	ContainerConfig
	HostConfig       HostConfig        `json:"HostConfig"`
	NetworkingConfig *NetworkingConfig `json:"NetworkingConfig,omitempty"`
}

// ContainerCreateResponse is the reply to POST /containers/create.
type ContainerCreateResponse struct {
	ID       string   `json:"Id"`
	Warnings []string `json:"Warnings"`
}

// ContainerWaitExitError is the error part of a wait reply.
type ContainerWaitExitError struct {
	Message string `json:"Message"`
}

// ContainerWaitResponse is the reply to POST /containers/{id}/wait.
type ContainerWaitResponse struct {
	StatusCode int64                   `json:"StatusCode"`
	Error      *ContainerWaitExitError `json:"Error"`
}

// ContainerSummary is one entry of GET /containers/json.
type ContainerSummary struct {
	ID         string            `json:"Id"`
	Names      []string          `json:"Names"`
	Image      string            `json:"Image"`
	ImageID    string            `json:"ImageID"`
	Command    string            `json:"Command"`
	Created    int64             `json:"Created"`
	Ports      []any             `json:"Ports"`
	SizeRw     int64             `json:"SizeRw,omitempty"`
	Labels     map[string]string `json:"Labels"`
	State      string            `json:"State"`
	Status     string            `json:"Status"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
}

// ContainerState is the State of an inspect reply.
type ContainerState struct {
	Status     string `json:"Status"`
	Running    bool   `json:"Running"`
	Paused     bool   `json:"Paused"`
	Restarting bool   `json:"Restarting"`
	OOMKilled  bool   `json:"OOMKilled"`
	Dead       bool   `json:"Dead"`
	Pid        int    `json:"Pid"`
	ExitCode   int    `json:"ExitCode"`
	Error      string `json:"Error"`
	StartedAt  string `json:"StartedAt"`
	FinishedAt string `json:"FinishedAt"`
	// Health is the health check's state, absent without a check.
	Health *Health `json:"Health,omitempty"`
	// Sanction is the last sanction a host module applied (a GPU overrun:
	// the container's GPU grant is revoked), absent if none.
	Sanction *Sanction `json:"Sanction,omitempty"`
}

// Sanction is State.Sanction: which host module, when, and its details
// (for the GPU: submit_ms, budget_ms, reason).
type Sanction struct {
	Module     string            `json:"Module"`
	Time       string            `json:"Time"`
	Attributes map[string]string `json:"Attributes"`
}

// Health is Docker's State.Health.
type Health struct {
	Status        string              `json:"Status"`
	FailingStreak int                 `json:"FailingStreak"`
	Log           []HealthcheckResult `json:"Log"`
}

// HealthcheckResult is one probe of State.Health.Log.
type HealthcheckResult struct {
	Start    string `json:"Start"`
	End      string `json:"End"`
	ExitCode int    `json:"ExitCode"`
	Output   string `json:"Output"`
}

// ContainerInspect is GET /containers/{id}/json (a subset).
type ContainerInspect struct {
	ID           string          `json:"Id"`
	Created      string          `json:"Created"`
	Path         string          `json:"Path"`
	Args         []string        `json:"Args"`
	State        ContainerState  `json:"State"`
	Image        string          `json:"Image"`
	Name         string          `json:"Name"`
	RestartCount int             `json:"RestartCount"`
	Driver       string          `json:"Driver"`
	Platform     string          `json:"Platform"`
	SizeRw       int64           `json:"SizeRw"`
	Config       ContainerConfig `json:"Config"`
	HostConfig   HostConfig      `json:"HostConfig"`
	Mounts       []MountPoint    `json:"Mounts"`
	// NetworkSettings has the address while the container runs.
	NetworkSettings NetworkSettings `json:"NetworkSettings"`
}

// NetworkSettings is an inspected container's networking (a subset).
type NetworkSettings struct {
	IPAddress string                      `json:"IPAddress"`
	Networks  map[string]EndpointSettings `json:"Networks"`
	// Ports are the published ports while the container runs (a picked
	// host port as picked), null for a port only exposed.
	Ports portmap.APIMap `json:"Ports"`
}

// Port is one entry of a container summary's Ports.
type Port struct {
	IP          string `json:"IP,omitempty"`
	PrivatePort uint16 `json:"PrivatePort"`
	PublicPort  uint16 `json:"PublicPort,omitempty"`
	Type        string `json:"Type"`
}

// EndpointSettings is a container's place on one network.
type EndpointSettings struct {
	Aliases     []string `json:"Aliases"`
	NetworkID   string   `json:"NetworkID,omitempty"`
	IPAddress   string   `json:"IPAddress"`
	IPPrefixLen int      `json:"IPPrefixLen,omitempty"`
	DNSNames    []string `json:"DNSNames"`
}

// JSONMessage is one line of the POST /images/create progress stream.
type JSONMessage struct {
	Status      string        `json:"status,omitempty"`
	Stream      string        `json:"stream,omitempty"`
	ID          string        `json:"id,omitempty"`
	Error       string        `json:"error,omitempty"`
	ErrorDetail *JSONMsgError `json:"errorDetail,omitempty"`
}

// JSONMsgError is the error detail of a JSONMessage.
type JSONMsgError struct {
	Message string `json:"message"`
}

// EventActor is what emitted an event.
type EventActor struct {
	ID         string            `json:"ID"`
	Attributes map[string]string `json:"Attributes"`
}

// EventMessage is one line of GET /events.
type EventMessage struct {
	Type     string     `json:"Type"`
	Action   string     `json:"Action"`
	Actor    EventActor `json:"Actor"`
	Scope    string     `json:"scope"`
	Time     int64      `json:"time"`
	TimeNano int64      `json:"timeNano"`
}

// ContainerStats is one reading of GET /containers/{id}/stats, in
// Docker's shape: memory_stats usage/limit, blkio writes, pids. CPU fields
// are present and zero: a wasm guest gives the engine no CPU accounting,
// which Wctr.CPU says rather than leaving it to be read as idle.
type ContainerStats struct {
	Read        string        `json:"read"`
	Preread     string        `json:"preread"`
	Name        string        `json:"name"`
	ID          string        `json:"id"`
	PidsStats   PidsStats     `json:"pids_stats"`
	MemoryStats MemoryStats   `json:"memory_stats"`
	CPUStats    CPUStats      `json:"cpu_stats"`
	PreCPUStats CPUStats      `json:"precpu_stats"`
	BlkioStats  BlkioStats    `json:"blkio_stats"`
	Wctr        WctrStatsInfo `json:"wctr"`
}

// PidsStats is the process count: 1 while running, else 0.
type PidsStats struct {
	Current uint64 `json:"current"`
}

// MemoryStats is the guest's linear memory and its limit.
type MemoryStats struct {
	Usage uint64 `json:"usage"`
	Limit uint64 `json:"limit"`
}

// CPUStats is Docker's CPU block, left at zero here.
type CPUStats struct {
	CPUUsage struct {
		TotalUsage uint64 `json:"total_usage"`
	} `json:"cpu_usage"`
	SystemCPUUsage uint64 `json:"system_cpu_usage"`
	OnlineCPUs     uint32 `json:"online_cpus"`
}

// BlkioStats carries the bytes written to the container's filesystem.
type BlkioStats struct {
	IOServiceBytesRecursive []BlkioEntry `json:"io_service_bytes_recursive"`
}

// BlkioEntry is one blkio counter.
type BlkioEntry struct {
	Major uint64 `json:"major"`
	Minor uint64 `json:"minor"`
	Op    string `json:"op"`
	Value uint64 `json:"value"`
}

// WctrStatsInfo is this engine's addition to a stats reading.
type WctrStatsInfo struct {
	Running  bool  `json:"running"`
	SizeRw   int64 `json:"size_rw"`
	LogBytes int64 `json:"log_bytes"`
	// CPU says why the CPU fields are zero.
	CPU string `json:"cpu"`
}

// SystemDataUsage is GET /system/df.
type SystemDataUsage struct {
	LayersSize int64              `json:"LayersSize"`
	Images     []ImageSummary     `json:"Images"`
	Containers []ContainerSummary `json:"Containers"`
	Volumes    []Volume           `json:"Volumes"`
	BuildCache []any              `json:"BuildCache"`
	// Storage is this engine's own addition: where its state lives and
	// how full that is. Docker clients ignore it.
	Storage *StorageUsage `json:"Storage,omitempty"`
}

// StorageUsage describes the engine's storage (see SystemDataUsage).
type StorageUsage struct {
	// Kind names the store: "directory /var/lib/wctr", "IndexedDB".
	Kind string `json:"Kind"`
	// Usage and Quota are bytes (-1: unknown); a browser reports its
	// estimate for the whole origin.
	Usage int64 `json:"Usage"`
	Quota int64 `json:"Quota"`
	// Persistent says the browser will not evict it under pressure.
	Persistent bool `json:"Persistent"`
	// Error is the last failure to store the engine's state, if any.
	Error string `json:"Error,omitempty"`
}

// FilesystemChange is one entry of GET /containers/{id}/changes; Kind is
// 0 modified, 1 added, 2 deleted.
type FilesystemChange struct {
	Path string `json:"Path"`
	Kind int    `json:"Kind"`
}

// ContainerPruneResponse is POST /containers/prune.
type ContainerPruneResponse struct {
	ContainersDeleted []string `json:"ContainersDeleted"`
	SpaceReclaimed    int64    `json:"SpaceReclaimed"`
}

// ImagePruneResponse is POST /images/prune.
type ImagePruneResponse struct {
	ImagesDeleted  []ImageDeleteResponseItem `json:"ImagesDeleted"`
	SpaceReclaimed int64                     `json:"SpaceReclaimed"`
}
