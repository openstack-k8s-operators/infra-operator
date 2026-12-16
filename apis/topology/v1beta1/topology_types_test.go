/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1beta1

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	"github.com/openstack-k8s-operators/lib-common/modules/common/helper"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newTopoTestHelper - a helper whose beforeObject lives in consumerNs, backed by
// a fake client preloaded with objs
func newTopoTestHelper(g *WithT, consumerNs string, objs ...client.Object) (*helper.Helper, client.Client) {
	s := runtime.NewScheme()
	g.Expect(AddToScheme(s)).To(Succeed())
	g.Expect(corev1.AddToScheme(s)).To(Succeed())

	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	consumer := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "consumer", Namespace: consumerNs},
	}
	h, err := helper.NewHelper(consumer, c, nil, s, logr.Discard())
	g.Expect(err).NotTo(HaveOccurred())
	return h, c
}

func topology(name, namespace string) *Topology {
	return &Topology{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
}

func TestEnsureTopologyRefRejectsForeignNamespace(t *testing.T) {
	g := NewWithT(t)
	target := topology("my-topology", "openstack")
	h, c := newTopoTestHelper(g, "tenant", target)

	_, _, err := EnsureTopologyRef(
		context.TODO(),
		h,
		&TopoRef{Name: "my-topology", Namespace: "openstack"},
		"someCR",
		nil,
	)

	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("Customizing namespace field is not supported"))

	// the foreign Topology must be left untouched
	got := &Topology{}
	g.Expect(c.Get(context.TODO(),
		types.NamespacedName{Name: "my-topology", Namespace: "openstack"}, got)).To(Succeed())
	g.Expect(got.GetFinalizers()).To(BeEmpty())
}

func TestEnsureTopologyRefAcceptsSameNamespace(t *testing.T) {
	g := NewWithT(t)
	target := topology("my-topology", "tenant")
	h, c := newTopoTestHelper(g, "tenant", target)

	_, _, err := EnsureTopologyRef(
		context.TODO(),
		h,
		&TopoRef{Name: "my-topology", Namespace: "tenant"},
		"someCR",
		nil,
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &Topology{}
	g.Expect(c.Get(context.TODO(),
		types.NamespacedName{Name: "my-topology", Namespace: "tenant"}, got)).To(Succeed())
	g.Expect(got.GetFinalizers()).To(ContainElement(h.GetFinalizer() + "-someCR"))
}

func TestEnsureDeletedTopologyRefStillCleansForeignNamespace(t *testing.T) {
	g := NewWithT(t)
	// a foreign ref finalized before the guard existed must remain removable
	target := topology("my-topology", "openstack")
	target.SetFinalizers([]string{"openstack.org/configmap-someCR"})
	h, c := newTopoTestHelper(g, "tenant", target)

	_, err := EnsureDeletedTopologyRef(
		context.TODO(),
		h,
		&TopoRef{Name: "my-topology", Namespace: "openstack"},
		"someCR",
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &Topology{}
	g.Expect(c.Get(context.TODO(),
		types.NamespacedName{Name: "my-topology", Namespace: "openstack"}, got)).To(Succeed())
	g.Expect(got.GetFinalizers()).To(BeEmpty())
}
