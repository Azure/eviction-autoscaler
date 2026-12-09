package v1

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
)

func TestAddToSchemeDecodesResources(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	decoder := serializer.NewCodecFactory(scheme).UniversalDeserializer()

	tests := []struct {
		name string
		json string
		want runtime.Object
	}{
		{
			name: "EvictionAutoScaler",
			json: `{"apiVersion":"eviction-autoscaler.azure.com/v1","kind":"EvictionAutoScaler",
				"metadata":{"name":"example","namespace":"default"},
				"spec":{"targetName":"workload","targetKind":"deployment"}}`,
			want: &EvictionAutoScaler{
				TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "EvictionAutoScaler"},
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
				Spec:       EvictionAutoScalerSpec{TargetName: "workload", TargetKind: "deployment"},
			},
		},
		{
			name: "EvictionAutoScalerList",
			json: `{"apiVersion":"eviction-autoscaler.azure.com/v1","kind":"EvictionAutoScalerList",
				"items":[{"metadata":{"name":"example","namespace":"default"},
				"spec":{"targetName":"workload","targetKind":"deployment"}}]}`,
			want: &EvictionAutoScalerList{
				TypeMeta: metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "EvictionAutoScalerList"},
				Items: []EvictionAutoScaler{{
					ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
					Spec:       EvictionAutoScalerSpec{TargetName: "workload", TargetKind: "deployment"},
				}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, gvk, err := decoder.Decode([]byte(tt.json), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if *gvk != GroupVersion.WithKind(tt.name) || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("decoded %s as %#v (%v), want %#v", tt.name, got, gvk, tt.want)
			}
		})
	}

	if _, err := scheme.New(GroupVersion.WithKind("WatchEvent")); err != nil {
		t.Fatalf("group-version metadata registration is missing: %v", err)
	}
}
