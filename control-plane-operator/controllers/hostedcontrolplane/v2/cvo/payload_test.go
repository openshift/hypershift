package cvo

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/stretchr/testify/require"
)

func TestPayloadFilter_Matches(t *testing.T) {
	filter := PayloadFilter("echo filter")
	for _, tt := range []struct {
		name string
		args []string
		want bool
	}{
		{name: "When a revision uses the previous rendering, it should recognize the filter", args: []string{"-c", "set -e\necho prepare\necho filter"}, want: true},
		{name: "When the script lacks the filter, it should not match", args: []string{"-c", "set -e\necho prepare"}},
		{name: "When the script does not fail closed, it should not match", args: []string{"-c", "echo prepare\necho filter"}},
		{name: "When script arguments are missing, it should not match"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := &corev1.PodSpec{InitContainers: []corev1.Container{{Name: "prepare-payload", Args: tt.args}}}
			require.Equal(t, tt.want, filter.Matches(spec))
		})
	}
}

func TestPayloadFilter_Apply(t *testing.T) {
	t.Run("When a filter is provided, it should retain the existing rendering", func(t *testing.T) {
		require.Equal(t, "set -e\necho prepare\necho filter", PayloadFilter("echo filter").apply("echo prepare"))
	})
	t.Run("When no filter is provided, it should leave the script unchanged", func(t *testing.T) {
		require.Equal(t, "echo prepare", PayloadFilter("").apply("echo prepare"))
	})
}
