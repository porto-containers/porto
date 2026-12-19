// Package postgres runs PostgreSQL on Porto-managed Kubernetes clusters through
// the CloudNativePG operator. An operator that Porto did not install is used as
// it is and never modified.
package postgres

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/porto-containers/porto/internal/kubeadmin"
)

const (
	OperatorVersion = "1.31.0"
	operatorDigest  = "8c21ba315125dc9b32f7c7e91dd25afd417b13865d5d4b1fd924b3387a404520"
	operatorURL     = "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v" + OperatorVersion + "/cnpg-" + OperatorVersion + ".yaml"
	ownerLabel      = "databases.porto.dev/owner"
	clusterCRD      = "clusters.postgresql.cnpg.io"
	hibernation     = "cnpg.io/hibernation"
	Port            = 5432
)

// Operator management sources.
const (
	ManagedByPorto    = "porto"
	ManagedByExternal = "external"
)

type OperatorStatus struct {
	Installed        bool   `json:"installed"`
	Ready            bool   `json:"ready"`
	ManagedBy        string `json:"managedBy,omitempty"`
	Version          string `json:"version,omitempty"`
	AvailableVersion string `json:"availableVersion"`
	Namespace        string `json:"namespace,omitempty"`
	Message          string `json:"message"`
}

type Cluster struct {
	Name           string `json:"name"`
	Namespace      string `json:"namespace"`
	State          string `json:"state"`
	Phase          string `json:"phase"`
	Instances      int64  `json:"instances"`
	ReadyInstances int64  `json:"readyInstances"`
	Primary        string `json:"primary,omitempty"`
	Image          string `json:"image,omitempty"`
	Storage        string `json:"storage,omitempty"`
	Managed        bool   `json:"managed"`
	CreatedAt      string `json:"createdAt"`
}

// Retained is the data kept from a deleted cluster.
type Retained struct {
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Database  string   `json:"database,omitempty"`
	Image     string   `json:"image,omitempty"`
	Storage   string   `json:"storage,omitempty"`
	Volumes   []string `json:"volumes"`
	DeletedAt string   `json:"deletedAt"`
}

type Inventory struct {
	Context  string         `json:"context"`
	Operator OperatorStatus `json:"operator"`
	Clusters []Cluster      `json:"clusters"`
	Retained []Retained     `json:"retained"`
}

type CreateRequest struct {
	Context      string `json:"context"`
	Namespace    string `json:"namespace"`
	Name         string `json:"name"`
	Instances    int    `json:"instances"`
	StorageGiB   int    `json:"storageGiB"`
	StorageClass string `json:"storageClass,omitempty"`
	Database     string `json:"database,omitempty"`
	Owner        string `json:"owner,omitempty"`
	Version      int    `json:"version,omitempty"`
}

type Target struct {
	Context   string `json:"context"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type Connection struct {
	Host         string `json:"host"`
	ReadOnlyHost string `json:"readOnlyHost"`
	Service      string `json:"service"`
	Port         int    `json:"port"`
	Database     string `json:"database"`
	Username     string `json:"username"`
	Password     string `json:"password,omitempty"`
	Secret       string `json:"secret"`
}

var (
	dnsLabel   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	className  = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
)

func invalid(format string, values ...any) error {
	return &kubeadmin.Error{Code: http.StatusBadRequest, Message: fmt.Sprintf(format, values...)}
}

func conflict(format string, values ...any) error {
	return &kubeadmin.Error{Code: http.StatusConflict, Message: fmt.Sprintf(format, values...)}
}

func (t Target) validate() error {
	// CloudNativePG appends suffixes to the name and limits it to 50 characters.
	if len(t.Name) > 50 || !dnsLabel.MatchString(t.Name) {
		return invalid("PostgreSQL cluster name must be a lowercase DNS label of at most 50 characters.")
	}
	if len(t.Namespace) > 63 || !dnsLabel.MatchString(t.Namespace) {
		return invalid("An explicit valid namespace is required.")
	}
	return nil
}

func (r CreateRequest) normalize() (CreateRequest, error) {
	if r.Namespace == "" {
		r.Namespace = "default"
	}
	if r.Instances == 0 {
		r.Instances = 1
	}
	if r.StorageGiB == 0 {
		r.StorageGiB = 1
	}
	if r.Database == "" {
		r.Database = "app"
	}
	if r.Owner == "" {
		r.Owner = r.Database
	}
	if err := (Target{r.Context, r.Namespace, r.Name}).validate(); err != nil {
		return r, err
	}
	if r.Instances < 1 || r.Instances > 9 {
		return r, invalid("PostgreSQL instances must be between 1 and 9.")
	}
	if r.StorageGiB < 1 || r.StorageGiB > 4096 {
		return r, invalid("PostgreSQL storage must be between 1 and 4096 GiB per instance.")
	}
	if r.StorageClass != "" && !className.MatchString(r.StorageClass) {
		return r, invalid("Invalid storage class name.")
	}
	if !identifier.MatchString(r.Database) || !identifier.MatchString(r.Owner) {
		return r, invalid("Database and owner must use lowercase letters, digits and underscores, up to 63 characters.")
	}
	if r.Database == "postgres" || strings.HasPrefix(r.Database, "template") {
		return r, invalid("Database %q is reserved by PostgreSQL.", r.Database)
	}
	if r.Owner == "postgres" || r.Owner == "streaming_replica" || strings.HasPrefix(r.Owner, "pg_") || strings.HasPrefix(r.Owner, "cnpg_") {
		return r, invalid("Owner %q is reserved by PostgreSQL or CloudNativePG.", r.Owner)
	}
	if r.Version != 0 && (r.Version < 14 || r.Version > 18) {
		return r, invalid("PostgreSQL major version must be between 14 and 18.")
	}
	return r, nil
}
