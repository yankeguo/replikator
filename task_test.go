package replikator

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
)

func TestTaskNewSession(t *testing.T) {
	defs, err := LoadTaskDefinitionsFromFile(filepath.Join("testdata", "task2.yaml"))
	require.NoError(t, err)

	tasks, err := defs.Build()
	require.NoError(t, err)

	first := tasks[0].NewSession(TaskOptions{})
	second := tasks[0].NewSession(TaskOptions{})
	require.NotNil(t, first)
	require.NotEqual(t, first.log.Data["session"], second.log.Data["session"])
	require.Contains(t, first.task.String(), "secrets default:auto-ops/mysecret1 -> default:.+/newsecret1")
}

func TestTaskOptionsValidateTasks(t *testing.T) {
	def := TaskDefinition{}
	def.Resource = "secrets"
	def.Source.Cluster = "default"
	def.Source.Namespace = "src-ns"
	def.Source.Name = "src"
	def.Target.Cluster = "cluster-b"
	def.Target.Namespace = ".+"
	task, err := def.Build()
	require.NoError(t, err)

	defaultClients := ClusterClient{
		Client:        kubernetesfake.NewSimpleClientset(),
		DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
	}
	bClients := ClusterClient{
		Client:        kubernetesfake.NewSimpleClientset(),
		DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
	}

	opts := TaskOptions{
		Clusters: map[string]ClusterClient{
			"default":   defaultClients,
			"cluster-b": bClients,
		},
	}
	require.NoError(t, opts.ValidateTasks(TaskList{task}))

	// Missing target cluster fails validation.
	err = (TaskOptions{
		Client:        defaultClients.Client,
		DynamicClient: defaultClients.DynamicClient,
	}).ValidateTasks(TaskList{task})
	require.Error(t, err)
	require.Contains(t, err.Error(), `target.cluster "cluster-b"`)

	// Missing source cluster fails validation.
	err = (TaskOptions{
		Clusters: map[string]ClusterClient{
			"cluster-b": bClients,
		},
	}).ValidateTasks(TaskList{task})
	require.Error(t, err)
	require.Contains(t, err.Error(), `source.cluster "default"`)
}
