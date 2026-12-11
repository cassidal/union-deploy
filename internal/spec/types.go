// Package spec defines the versioned, host-local resource configuration.
package spec

const APIVersion = "union/v1"

type Kind string

const (
	KindNepod             Kind = "Nepod"
	KindBackupRepository  Kind = "BackupRepository"
	KindBackupDestination Kind = "BackupDestination"
)

type Metadata struct {
	ID string `json:"id"`
}

// Document is desired state only. Generation belongs to stored state and the
// apply response; clients cannot set it inside a resource.
type Document[T any] struct {
	APIVersion string   `json:"apiVersion"`
	Kind       Kind     `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       T        `json:"spec"`
}

func (d Document[T]) ResourceKind() Kind { return d.Kind }
func (d Document[T]) ResourceID() string { return d.Metadata.ID }

type Resource interface {
	ResourceKind() Kind
	ResourceID() string
}

type Nepod = Document[NepodSpec]
type BackupRepository = Document[BackupRepositorySpec]
type BackupDestination = Document[BackupDestinationSpec]

type DesiredState string

const (
	StateRunning   DesiredState = "running"
	StateSuspended DesiredState = "suspended"
)

const DockerProfile = "docker"

type NepodSpec struct {
	InitialBackup string        `json:"initialBackup,omitempty"`
	Profile       string        `json:"profile,omitempty"`
	State         DesiredState  `json:"state"`
	Container     Container     `json:"container"`
	Data          []Data        `json:"data,omitempty"`
	Backup        *BackupPolicy `json:"backup,omitempty"`
}

type Container struct {
	Image       string            `json:"image"`
	Mounts      []Mount           `json:"mounts,omitempty"`
	Ports       []Port            `json:"ports"`
	Environment map[string]string `json:"environment,omitempty"`
	Secrets     map[string]string `json:"secrets,omitempty"`
	Healthcheck Healthcheck       `json:"healthcheck"`
}

type Data struct {
	ID string `json:"id"`
}

type Mount struct {
	Data   string `json:"data"`
	Target string `json:"target"`
}

type Port struct {
	HostIP        string `json:"hostIP"`
	HostPort      uint16 `json:"hostPort"`
	ContainerPort uint16 `json:"containerPort"`
}

type Healthcheck struct {
	Type    string `json:"type"`
	URL     string `json:"url"`
	Timeout string `json:"timeout"`
}

type BackupPolicy struct {
	Method       string   `json:"method"`
	Every        string   `json:"every"`
	Destinations []string `json:"destinations"`
}

// Repository storage paths are generated from IDs by the agent, never accepted
// from the remote caller. TLS files and credentials are secret references.
type BackupRepositorySpec struct {
	Listen         string `json:"listen"`
	QuotaBytes     int64  `json:"quotaBytes"`
	AppendOnly     bool   `json:"appendOnly"`
	TLSCertSecret  string `json:"tlsCertSecret"`
	TLSKeySecret   string `json:"tlsKeySecret"`
	HTPasswdSecret string `json:"htpasswdSecret"`
}

type BackupDestinationSpec struct {
	URL                 string `json:"url"`
	CACertSecret        string `json:"caCertSecret"`
	UsernameSecret      string `json:"usernameSecret"`
	PasswordSecret      string `json:"passwordSecret"`
	RepositoryKeySecret string `json:"repositoryKeySecret"`
}

// References are checked by API admission against local state. Secret files
// can change later and must be checked again by the future executor.
type References struct {
	Secrets      []string `json:"secrets"`
	Destinations []string `json:"destinations"`
}
