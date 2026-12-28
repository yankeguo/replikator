package replikator

import "time"

const (
	// DefaultClusterName is the cluster name used when none is specified.
	DefaultClusterName = "default"

	// FieldManagerReplikator is the server-side apply field manager recorded on replicas.
	FieldManagerReplikator = "io.github.yankeguo/replikator"

	// AnnotationManaged marks an object as a replica owned by this process.
	AnnotationManaged = "replikator.yankeguo.github.io/managed"
	// AnnotationSourceCluster is the configured cluster name of the object this replica was copied from.
	AnnotationSourceCluster = "replikator.yankeguo.github.io/source-cluster"
	// AnnotationSourceNamespace is the namespace of the object this replica was copied from.
	AnnotationSourceNamespace = "replikator.yankeguo.github.io/source-namespace"
	// AnnotationSourceName is the name of the object this replica was copied from.
	AnnotationSourceName = "replikator.yankeguo.github.io/source-name"

	defaultFullSyncInterval   = 10 * time.Minute
	defaultWatchRetryInterval = 5 * time.Second
	watchRestartInterval      = time.Second
	defaultPollInterval       = 10 * time.Second
	javascriptTimeout         = 2 * time.Second
)
