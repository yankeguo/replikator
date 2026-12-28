# Replikator

Replikator watches Kubernetes resources in a source namespace and continuously replicates them into matching namespaces within the same cluster or across clusters.

## Language

**Cluster**:
A named Kubernetes cluster configured for reading sources or writing **Replicas**. The unnamed fallback cluster is `default`.
_Avoid_: Environment, context, target cluster client

**Source**:
The single Kubernetes resource in a **Cluster** and namespace that a **Task** watches and copies from.
_Avoid_: Origin, upstream object

**Target**:
The destination **Cluster**, namespace matching pattern, and resource name where a **Task** writes **Replicas**.
_Avoid_: Destination, sink

**Replica**:
A Kubernetes resource created and kept in sync by a **Task** in a **Target** namespace, stamped with ownership annotations so deletion only affects managed copies.
_Avoid_: Copy, mirror, downstream object

**Replica Projection**:
The pure transformation and identity rules that convert a **Source** object into a sanitized, annotated **Replica**, compute its change fingerprint, and verify ownership.
_Avoid_: Modifier, pipeline, transformer

**Task**:
A validated, cluster-bound replication rule linking one **Source**, one **Target**, and one **Replica Projection**.
_Avoid_: Job, rule definition, spec

**Session**:
A running reconciliation and watch loop that executes a single **Task** until cancelled.
_Avoid_: Worker, controller, watcher
