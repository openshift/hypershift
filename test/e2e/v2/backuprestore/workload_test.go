//go:build e2ev2 && backuprestore

package backuprestore

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestDataSentinelCheck(t *testing.T) {
	stored := func(uid types.UID, value string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: dataSentinelConfigMapName, Namespace: UserWorkloadNamespace, UID: uid},
			Data:       map[string]string{"value": value},
		}
	}

	tests := []struct {
		name    string
		stored  *corev1.ConfigMap
		uid     types.UID
		wantErr bool
	}{
		{name: "same UID and value", stored: stored("uid-1", "v"), uid: "uid-1"},
		{name: "recreated with a new UID", stored: stored("uid-2", "v"), uid: "uid-1", wantErr: true},
		{name: "value changed", stored: stored("uid-1", "other"), uid: "uid-1", wantErr: true},
		{name: "ConfigMap missing", uid: "uid-1", wantErr: true},
		{name: "never created", stored: stored("uid-1", "v"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder()
			if tt.stored != nil {
				builder = builder.WithObjects(tt.stored)
			}
			sentinel := &DataSentinel{Value: "v", UID: tt.uid}
			err := sentinel.Check(t.Context(), builder.Build())
			if (err != nil) != tt.wantErr {
				t.Fatalf("Check() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
