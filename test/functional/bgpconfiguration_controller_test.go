/*
Copyright 2022.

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

package functional_test

import (
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2" //revive:disable:dot-imports
	. "github.com/onsi/gomega"    //revive:disable:dot-imports
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	frrk8sv1 "github.com/metallb/frr-k8s/api/v1beta1"
	networkv1 "github.com/openstack-k8s-operators/infra-operator/apis/network/v1beta1"
	"github.com/openstack-k8s-operators/lib-common/modules/common/condition"
	//revive:disable-next-line:dot-imports
	. "github.com/openstack-k8s-operators/lib-common/modules/common/test/helpers"
	corev1 "k8s.io/api/core/v1"
	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// createLabelledPod creates a running pod on worker-0 carrying labels, used to exercise
// the predictableip label the BGPConfiguration controller reads off pods.
func createLabelledPod(name types.NamespacedName, labels map[string]string, annotations map[string]string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name.Name,
			Namespace:   name.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "foo",
					Image: "foo:latest",
					Ports: []corev1.ContainerPort{{ContainerPort: 80}},
				},
			},
			TerminationGracePeriodSeconds: func() *int64 { i := int64(0); return &i }(),
			NodeName:                      "worker-0",
		},
	}
	Expect(k8sClient.Create(ctx, pod)).Should(Succeed())
	th.SimulatePodPhaseRunning(name)

	return pod
}

var _ = Describe("BGPConfiguration controller", func() {
	var bgpcfgName types.NamespacedName
	var meallbFRRCfgName types.NamespacedName
	frrCfgNamespace := "openshift-frr-k8s"

	When("a default BGPConfiguration gets created", func() {
		BeforeEach(func() {
			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()
			DeferCleanup(th.DeleteInstance, bgpcfg)
		})

		It("should have created a BGPConfiguration with default FRRConfigurationNamespace", func() {
			Eventually(func(g Gomega) {
				bgpcfg := GetBGPConfiguration(bgpcfgName)
				g.Expect(bgpcfg).To(Not(BeNil()))
				g.Expect(bgpcfg.Spec.FRRConfigurationNamespace).To(Equal(frrCfgNamespace))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("a BGPConfiguration CR is deleted, finalizer logic removes owned FRRConfiguration objects", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace
		var bgpcfg client.Object

		BeforeEach(func() {
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)
			// create a FRR configuration for a node
			meallbFRRCfgName = types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"}
			meallbFRRCfg := CreateFRRConfiguration(meallbFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfg).To(Not(BeNil()))

			// create a nad config with gateway
			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg = CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			// create pod without NAD annotation
			th.CreatePod(podName, map[string]string{}, GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = metallbNS.Name

			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, meallbFRRCfg)
		})

		It("should remove all owned FRRConfiguration objects after deletion", func() {
			pod := th.GetPod(podName)
			Expect(pod).To(Not(BeNil()))

			// Delete the BGPConfiguration CR.
			th.DeleteInstance(bgpcfg)

			// validate that the pod frr cfg is gone
			frr := &frrk8sv1.FRRConfiguration{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, podFrrName, frr)).Should(Not(Succeed()))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("A pod with NAD gets created but node FRR reference configuration missing", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace

		BeforeEach(func() {
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)

			// create a nad config with gateway
			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			// create pod with NAD annotation
			th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = frrCfgNamespace

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
		})

		It("should NOT have created a FRRConfiguration for the pod", func() {
			pod := th.GetPod(podName)
			Expect(pod).To(Not(BeNil()))

			frr := &frrk8sv1.FRRConfiguration{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, podFrrName, frr)).Should(Not(Succeed()))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("a pod gets created", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace

		BeforeEach(func() {
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)
			// create a FRR configuration for a node
			meallbFRRCfgName = types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"}
			meallbFRRCfg := CreateFRRConfiguration(meallbFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfg).To(Not(BeNil()))

			// TODO test without GW?
			// create a nad config with gateway
			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			// create pod without NAD annotation
			th.CreatePod(podName, map[string]string{}, GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = metallbNS.Name

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, meallbFRRCfg)
		})

		It("should NOT have created a FRRConfiguration for the pod", func() {
			pod := th.GetPod(podName)
			Expect(pod).To(Not(BeNil()))

			frr := &frrk8sv1.FRRConfiguration{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, podFrrName, frr)).Should(Not(Succeed()))
			}, timeout, interval).Should(Succeed())
		})

		When("NAD annotation gets added to the pod", func() {
			BeforeEach(func() {
				pod := th.GetPod(podName)
				Expect(pod).To(Not(BeNil()))

				pod.Annotations = GetPodAnnotation(namespace)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Update(ctx, pod)).Should(Succeed())
				}, timeout, interval).Should(Succeed())
			})

			It("should have created a FRRConfiguration for the pod", func() {
				pod := th.GetPod(podName)
				Expect(pod).To(Not(BeNil()))

				podFrrName := podName.Namespace + "-" + podName.Name
				Eventually(func(g Gomega) {
					frr := GetFRRConfiguration(types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName})
					g.Expect(frr).To(Not(BeNil()))
					g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
				}, timeout, interval).Should(Succeed())

			})
		})

		When("another pod with NAD annotation gets created", func() {
			var podName types.NamespacedName

			BeforeEach(func() {
				podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
				// create pod with NAD annotation
				th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
				th.SimulatePodPhaseRunning(podName)
			})

			It("should have created a FRRConfiguration for the pod2", func() {
				pod := th.GetPod(podName)
				Expect(pod).To(Not(BeNil()))

				podFrrName := podName.Namespace + "-" + podName.Name
				Eventually(func(g Gomega) {
					frr := GetFRRConfiguration(types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName})
					g.Expect(frr).To(Not(BeNil()))
					g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
				}, timeout, interval).Should(Succeed())

			})
		})
	})

	When("a pod gets re-created on another node", func() {
		var podFrrNameList []types.NamespacedName
		var podNameList []types.NamespacedName

		BeforeEach(func() {
			metallbNS := th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)
			// create a FRR configuration for 2 nodes
			meallbFRRCfgWorker0 := CreateFRRConfiguration(
				types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"},
				GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfgWorker0).To(Not(BeNil()))
			meallbFRRCfgWorker1 := CreateFRRConfiguration(
				types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-1"},
				GetMetalLBFRRConfigurationSpec("worker-1"))
			Expect(meallbFRRCfgWorker1).To(Not(BeNil()))

			// create a nad config with gateway
			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podNameList = []types.NamespacedName{
				{Namespace: namespace, Name: "foo"},
				{Namespace: namespace, Name: "bar"},
			}

			for _, podName := range podNameList {
				// create pod with NAD annotation
				th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
				th.SimulatePodPhaseRunning(podName)

				podFrrName := types.NamespacedName{
					Name:      podName.Namespace + "-" + podName.Name,
					Namespace: metallbNS.Name,
				}
				podFrrNameList = append(podFrrNameList, podFrrName)

				Eventually(func(g Gomega) {
					frr := GetFRRConfiguration(podFrrName)
					g.Expect(frr).To(Not(BeNil()))
				}, timeout, interval).Should(Succeed())
			}

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, meallbFRRCfgWorker0)
			DeferCleanup(th.DeleteInstance, meallbFRRCfgWorker1)
		})

		It("should re-create/update the FRRConfiguration with the new nodeselector", func() {
			// delete pod foo
			pod := th.GetPod(podNameList[0])
			Expect(pod).To(Not(BeNil()))
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Delete(ctx, pod)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			// validate that the corresponding frr cfg is gone
			frr := &frrk8sv1.FRRConfiguration{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, podFrrNameList[0], frr)).Should(Not(Succeed()))
			}, timeout, interval).Should(Succeed())

			// re-create pod on different node
			th.CreatePod(podNameList[0], GetPodAnnotation(namespace), GetPodSpec("worker-1"))
			th.SimulatePodPhaseRunning(podNameList[0])

			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(podFrrNameList[0])
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.NodeSelector.MatchLabels).Should(BeEquivalentTo(
					map[string]string{
						corev1.LabelHostname: "worker-1",
					}))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("a pod with NAD gets deleted", func() {
		var podFrrNameList []types.NamespacedName
		var podNameList []types.NamespacedName

		BeforeEach(func() {
			metallbNS := th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)
			// create a FRR configuration for a node
			meallbFRRCfgName = types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"}
			meallbFRRCfg := CreateFRRConfiguration(meallbFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfg).To(Not(BeNil()))

			// create a nad config with gateway
			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podNameList = []types.NamespacedName{
				{Namespace: namespace, Name: "foo"},
				{Namespace: namespace, Name: "bar"},
			}

			for _, podName := range podNameList {
				// create pod with NAD annotation
				th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
				th.SimulatePodPhaseRunning(podName)

				podFrrName := types.NamespacedName{
					Name:      podName.Namespace + "-" + podName.Name,
					Namespace: metallbNS.Name,
				}
				podFrrNameList = append(podFrrNameList, podFrrName)

				Eventually(func(g Gomega) {
					frr := GetFRRConfiguration(podFrrName)
					g.Expect(frr).To(Not(BeNil()))
				}, timeout, interval).Should(Succeed())
			}

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, meallbFRRCfg)
		})

		It("should delete the FRRConfiguration when on pod gets deleted", func() {
			// delete pod foo
			pod := th.GetPod(podNameList[0])
			Expect(pod).To(Not(BeNil()))
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Delete(ctx, pod)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			// validate that the corresponding frr cfg is gone
			frr := &frrk8sv1.FRRConfiguration{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, podFrrNameList[0], frr)).Should(Not(Succeed()))
			}, timeout, interval).Should(Succeed())
		})

		It("should delete all FRRConfiguration when all pod gets deleted", func() {
			// delete all pod
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.DeleteAllOf(
					ctx,
					&corev1.Pod{},
					client.InNamespace(podNameList[0].Namespace),
				)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			for idx := range podNameList {
				// validate that the frr cfgs are gone
				frr := &frrk8sv1.FRRConfiguration{}
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, podFrrNameList[idx], frr)).Should(Not(Succeed()))
				}, timeout, interval).Should(Succeed())
			}
		})
	})

	When("a pod with unquoted string NAD annotation gets created", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace

		BeforeEach(func() {
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)
			meallbFRRCfgName = types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"}
			meallbFRRCfg := CreateFRRConfiguration(meallbFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfg).To(Not(BeNil()))

			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			th.CreatePod(podName, GetPodAnnotationUnquotedString(namespace), GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = metallbNS.Name

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, meallbFRRCfg)
		})

		It("should have created a FRRConfiguration for the pod", func() {
			pod := th.GetPod(podName)
			Expect(pod).To(Not(BeNil()))

			podFrrName := podName.Namespace + "-" + podName.Name
			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName})
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("a pod with quoted string NAD annotation gets created", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace

		BeforeEach(func() {
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)
			meallbFRRCfgName = types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"}
			meallbFRRCfg := CreateFRRConfiguration(meallbFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfg).To(Not(BeNil()))

			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			th.CreatePod(podName, GetPodAnnotationQuotedString(namespace), GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = metallbNS.Name

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, meallbFRRCfg)
		})

		It("should have created a FRRConfiguration for the pod", func() {
			pod := th.GetPod(podName)
			Expect(pod).To(Not(BeNil()))

			podFrrName := podName.Namespace + "-" + podName.Name
			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName})
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
			}, timeout, interval).Should(Succeed())
		})
	})

	When("a pod with predictableip label gets created", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace

		BeforeEach(func() {
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(metallbNS.Name)
			// create a FRR configuration for a node
			meallbFRRCfgName = types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"}
			meallbFRRCfg := CreateFRRConfiguration(meallbFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfg).To(Not(BeNil()))

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			// create pod with predictableip label but no NAD annotation
			podLabels := map[string]string{
				networkv1.PredictableIPLabel: "172.67.0.102",
			}

			// Create pod directly with labels
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName.Name,
					Namespace: podName.Namespace,
					Labels:    podLabels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "foo",
							Image: "foo:latest",
							Ports: []corev1.ContainerPort{
								{
									ContainerPort: 80,
								},
							},
						},
					},
					TerminationGracePeriodSeconds: func() *int64 { i := int64(0); return &i }(),
					NodeName:                      "worker-0",
				},
			}
			Expect(k8sClient.Create(ctx, pod)).Should(Succeed())
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = metallbNS.Name

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, meallbFRRCfg)
			DeferCleanup(th.DeleteInstance, pod)
		})

		It("should have created a FRRConfiguration for the pod with predictableip", func() {
			pod := th.GetPod(podName)
			Expect(pod).To(Not(BeNil()))
			Expect(pod.Labels[networkv1.PredictableIPLabel]).To(Equal("172.67.0.102"))

			podFrrName := podName.Namespace + "-" + podName.Name
			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName})
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes).To(ContainElement("172.67.0.102/32"))
			}, timeout, interval).Should(Succeed())
		})

		When("NAD annotation gets added to the pod with predictableip", func() {
			BeforeEach(func() {
				// create a nad config with gateway
				nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())
				DeferCleanup(th.DeleteInstance, nad)

				pod := th.GetPod(podName)
				Expect(pod).To(Not(BeNil()))

				pod.Annotations = GetPodAnnotation(namespace)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Update(ctx, pod)).Should(Succeed())
				}, timeout, interval).Should(Succeed())
			})

			It("should have created a FRRConfiguration with both NAD and predictableip prefixes", func() {
				pod := th.GetPod(podName)
				Expect(pod).To(Not(BeNil()))
				Expect(pod.Labels[networkv1.PredictableIPLabel]).To(Equal("172.67.0.102"))

				podFrrName := podName.Namespace + "-" + podName.Name
				Eventually(func(g Gomega) {
					frr := GetFRRConfiguration(types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName})
					g.Expect(frr).To(Not(BeNil()))
					// Should have both the NAD IP and the predictable IP
					g.Expect(frr.Spec.BGP.Routers[0].Prefixes).To(ContainElement("172.17.0.40/32"))  // NAD IP
					g.Expect(frr.Spec.BGP.Routers[0].Prefixes).To(ContainElement("172.67.0.102/32")) // Predictable IP
				}, timeout, interval).Should(Succeed())
			})
		})
	})

	When("FRR migration namespace exists (OpenShift 4.20+ migration)", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace
		var migrationNS *corev1.Namespace

		BeforeEach(func() {
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseLegacyFRRNamespace(metallbNS.Name)

			// Use a unique namespace name to avoid envtest namespace leak
			migrationNSName := "frr-migration-" + namespace
			migrationNS = th.CreateNamespace(migrationNSName)
			UseFRRNamespace(migrationNSName)

			migrationFRRCfgName := types.NamespacedName{Namespace: migrationNS.Name, Name: "worker-0"}
			migrationFRRCfg := CreateFRRConfiguration(migrationFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(migrationFRRCfg).To(Not(BeNil()))

			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = migrationNS.Name

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, migrationFRRCfg)
		})

		It("should create FRRConfiguration in the migration namespace instead of metallb-system", func() {
			pod := th.GetPod(podName)
			Expect(pod).To(Not(BeNil()))

			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(types.NamespacedName{Namespace: migrationNS.Name, Name: podFrrName.Name})
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Namespace).To(Equal(migrationNS.Name))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
			}, timeout, interval).Should(Succeed())

			frr := &frrk8sv1.FRRConfiguration{}
			Consistently(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName.Name}, frr)
				g.Expect(err).To(HaveOccurred())
				g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
			}, timeout, interval).Should(Succeed())
		})
	})

	When("existing FRRConfigurations in old namespace get migrated to new namespace", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var metallbNS *corev1.Namespace

		BeforeEach(func() {
			// Start out pre-migration: the cluster's FRR lives in the legacy namespace
			// and the migration namespace does not exist yet.
			metallbNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseLegacyFRRNamespace(metallbNS.Name)

			meallbFRRCfgName := types.NamespacedName{Namespace: metallbNS.Name, Name: "worker-0"}
			meallbFRRCfg := CreateFRRConfiguration(meallbFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(meallbFRRCfg).To(Not(BeNil()))

			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = metallbNS.Name

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, meallbFRRCfg)
		})

		It("should migrate FRRConfigurations from old namespace and clean up", func() {
			// First verify the FRRConfiguration exists in the old namespace
			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(types.NamespacedName{Namespace: metallbNS.Name, Name: podFrrName.Name})
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
			}, timeout, interval).Should(Succeed())

			// Now simulate OCP 4.20 upgrade: create the migration namespace and
			// add the reference FRRConfiguration there
			migrationNSName := "frr-migration-" + namespace
			migrationNS := th.CreateNamespace(migrationNSName)
			migrationFRRCfg := CreateFRRConfiguration(
				types.NamespacedName{Namespace: migrationNS.Name, Name: "worker-0"},
				GetMetalLBFRRConfigurationSpec("worker-0"),
			)
			Expect(migrationFRRCfg).To(Not(BeNil()))

			UseFRRNamespace(migrationNSName)
			DeferCleanup(th.DeleteInstance, migrationFRRCfg)

			// Trigger a reconcile by updating the pod
			pod := th.GetPod(podName)
			if pod.Annotations == nil {
				pod.Annotations = map[string]string{}
			}
			pod.Annotations["trigger-reconcile"] = "true"
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Update(ctx, pod)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			// Verify FRRConfiguration is created in the new namespace
			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(types.NamespacedName{
					Namespace: migrationNS.Name,
					Name:      podFrrName.Name,
				})
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
			}, timeout, interval).Should(Succeed())

			// Verify old FRRConfiguration in metallb-system is cleaned up
			Eventually(func(g Gomega) {
				frr := &frrk8sv1.FRRConfiguration{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: metallbNS.Name,
					Name:      podFrrName.Name,
				}, frr)
				g.Expect(err).To(HaveOccurred())
				g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
			}, timeout, interval).Should(Succeed())
		})
	})

	When("legacy FRRConfigurations in metallb-system are cleaned up after default namespace change", func() {
		var podFrrName types.NamespacedName
		var podName types.NamespacedName
		var legacyNS *corev1.Namespace

		BeforeEach(func() {
			// Create the new default namespace (openshift-frr-k8s)
			defaultNS := th.CreateNamespace(frrCfgNamespace + "-" + namespace)
			UseFRRNamespace(defaultNS.Name)

			defaultFRRCfgName := types.NamespacedName{Namespace: defaultNS.Name, Name: "worker-0"}
			defaultFRRCfg := CreateFRRConfiguration(defaultFRRCfgName, GetMetalLBFRRConfigurationSpec("worker-0"))
			Expect(defaultFRRCfg).To(Not(BeNil()))

			// Create the legacy metallb-system namespace with an owned FRRConfiguration
			legacyNS = th.CreateNamespace("metallb-system-" + namespace)
			UseLegacyFRRNamespace(legacyNS.Name)

			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)

			podFrrName.Name = podName.Namespace + "-" + podName.Name
			podFrrName.Namespace = defaultNS.Name

			DeferCleanup(th.DeleteInstance, bgpcfg)
			DeferCleanup(th.DeleteInstance, nad)
			DeferCleanup(th.DeleteInstance, defaultFRRCfg)
		})

		It("should clean up owned FRRConfigurations from the legacy metallb-system namespace", func() {
			// Wait for the FRRConfiguration to be created in the new default namespace
			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(types.NamespacedName{Namespace: podFrrName.Namespace, Name: podFrrName.Name})
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes[0]).To(Equal("172.17.0.40/32"))
			}, timeout, interval).Should(Succeed())

			// Create an owned FRRConfiguration in the legacy namespace to simulate a pre-upgrade state
			legacyFRR := CreateFRRConfiguration(
				types.NamespacedName{Namespace: legacyNS.Name, Name: podFrrName.Name},
				GetMetalLBFRRConfigurationSpec("worker-0"),
			)
			Expect(legacyFRR).To(Not(BeNil()))

			// Add owner labels matching the BGPConfiguration so cleanup will target it
			frr := &frrk8sv1.FRRConfiguration{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: legacyNS.Name, Name: podFrrName.Name}, frr)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			bgpcfg := GetBGPConfiguration(bgpcfgName)
			frr.Labels = map[string]string{
				"bgpconfiguration.openstack.org/name":      bgpcfg.Name,
				"bgpconfiguration.openstack.org/namespace": bgpcfg.Namespace,
			}
			Expect(k8sClient.Update(ctx, frr)).Should(Succeed())

			// Trigger reconcile
			pod := th.GetPod(podName)
			if pod.Annotations == nil {
				pod.Annotations = map[string]string{}
			}
			pod.Annotations["trigger-reconcile"] = "true"
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Update(ctx, pod)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			// Verify the legacy FRRConfiguration is cleaned up
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: legacyNS.Name,
					Name:      podFrrName.Name,
				}, &frrk8sv1.FRRConfiguration{})
				g.Expect(err).To(HaveOccurred())
				g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
			}, timeout, interval).Should(Succeed())
		})
	})
})

// A BGPConfiguration is a namespaced resource, but reconciling one makes the operator
// write BGP routing configuration into the cluster's FRR namespace with its own
// cluster-wide permissions. spec.frrConfigurationNamespace used to decide where those
// writes went; it is ignored now, and the namespace comes from the operator
// configuration alone.
var _ = Describe("BGPConfiguration with a spec-declared FRR namespace", func() {
	var frrNS *corev1.Namespace
	var unrelatedNS *corev1.Namespace
	var bgpcfg client.Object
	var podName types.NamespacedName
	var podFrrName types.NamespacedName

	BeforeEach(func() {
		// A cluster that predates OpenShift 4.20: there is no migration namespace, so
		// the FRR namespace is the legacy one. This is where the spec field used to
		// take effect, because it was the fallback the migration namespace was
		// compared against.
		UseFRRNamespace("frr-migration-does-not-exist-" + namespace)
		frrNS = th.CreateNamespace("metallb-system-" + namespace)
		UseLegacyFRRNamespace(frrNS.Name)

		// the per-node FRRConfiguration the operator clones neighbors and ASN from
		nodeFRRCfg := CreateFRRConfiguration(
			types.NamespacedName{Namespace: frrNS.Name, Name: "worker-0"},
			GetMetalLBFRRConfigurationSpec("worker-0"))
		Expect(nodeFRRCfg).To(Not(BeNil()))
		DeferCleanup(th.DeleteInstance, nodeFRRCfg)

		nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())
		DeferCleanup(th.DeleteInstance, nad)

		// the namespace the BGPConfiguration asks for, which must not be written to
		unrelatedNS = th.CreateNamespace("unrelated-" + namespace)

		bgpcfg = CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(unrelatedNS.Name))
		DeferCleanup(th.DeleteInstance, bgpcfg)

		podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
		th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
		th.SimulatePodPhaseRunning(podName)

		podFrrName = types.NamespacedName{
			Namespace: frrNS.Name,
			Name:      podName.Namespace + "-" + podName.Name,
		}
	})

	It("should write to the operator-configured FRR namespace instead", func() {
		// Without this fix the FRRConfiguration lands in unrelatedNS, a namespace
		// whoever created the BGPConfiguration need have no access to.
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, podFrrName, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
		}, timeout, interval).Should(Succeed())

		Consistently(func(g Gomega) {
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: unrelatedNS.Name,
				Name:      podFrrName.Name,
			}, &frrk8sv1.FRRConfiguration{})
			g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
		}, timeout, interval).Should(Succeed())
	})
})

// Earlier versions wrote FRRConfigurations to the namespace named in
// spec.frrConfigurationNamespace. That field is ignored now, so an upgraded operator
// would never look there again, and anything left behind would keep advertising its
// routes forever. The owner labels are what make those objects findable.
var _ = Describe("BGPConfiguration upgraded from a spec-declared FRR namespace", func() {
	var frrNS *corev1.Namespace
	var strandedNS *corev1.Namespace
	var bgpcfg client.Object
	var bgpcfgName types.NamespacedName
	var podFrrName, strandedName types.NamespacedName

	BeforeEach(func() {
		frrNS = th.CreateNamespace("openshift-frr-k8s-" + namespace)
		UseFRRNamespace(frrNS.Name)

		nodeFRRCfg := CreateFRRConfiguration(
			types.NamespacedName{Namespace: frrNS.Name, Name: "worker-0"},
			GetMetalLBFRRConfigurationSpec("worker-0"))
		Expect(nodeFRRCfg).To(Not(BeNil()))
		DeferCleanup(th.DeleteInstance, nodeFRRCfg)

		nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())
		DeferCleanup(th.DeleteInstance, nad)

		bgpcfg = CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
		bgpcfgName = types.NamespacedName{Name: bgpcfg.GetName(), Namespace: bgpcfg.GetNamespace()}

		podName := types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
		th.CreatePod(podName, GetPodAnnotation(namespace), GetPodSpec("worker-0"))
		th.SimulatePodPhaseRunning(podName)

		podFrrName = types.NamespacedName{
			Namespace: frrNS.Name,
			Name:      podName.Namespace + "-" + podName.Name,
		}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, podFrrName, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
		}, timeout, interval).Should(Succeed())

		// stand in for what an earlier operator wrote to the namespace the spec named
		strandedNS = th.CreateNamespace("custom-frr-" + namespace)
		strandedName = types.NamespacedName{Namespace: strandedNS.Name, Name: podFrrName.Name}
		stranded := CreateFRRConfiguration(strandedName, GetMetalLBFRRConfigurationSpec("worker-0"))
		Expect(stranded).To(Not(BeNil()))

		groupLabel := "bgpconfiguration.openstack.org"
		frr := &frrk8sv1.FRRConfiguration{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, strandedName, frr)).Should(Succeed())
			frr.Labels = map[string]string{
				groupLabel + "/name":      bgpcfgName.Name,
				groupLabel + "/namespace": bgpcfgName.Namespace,
				groupLabel + "/pod-name":  podName.Name,
			}
			g.Expect(k8sClient.Update(ctx, frr)).Should(Succeed())
		}, timeout, interval).Should(Succeed())
	})

	It("should withdraw it while the BGPConfiguration is still active", func() {
		// touch the CR so a reconcile runs after the stranded object exists
		Eventually(func(g Gomega) {
			cr := GetBGPConfiguration(bgpcfgName)
			cr.Annotations = map[string]string{"trigger-reconcile": "true"}
			g.Expect(k8sClient.Update(ctx, cr)).Should(Succeed())
		}, timeout, interval).Should(Succeed())

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, strandedName, &frrk8sv1.FRRConfiguration{})
			g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
		}, timeout, interval).Should(Succeed())

		// the one in the namespace actually in use stays
		Expect(k8sClient.Get(ctx, podFrrName, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
	})

	It("should withdraw it when the BGPConfiguration is deleted", func() {
		th.DeleteInstance(bgpcfg)

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, strandedName, &frrk8sv1.FRRConfiguration{})
			g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
			err = k8sClient.Get(ctx, podFrrName, &frrk8sv1.FRRConfiguration{})
			g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
		}, timeout, interval).Should(Succeed())
	})
})

// A cluster can run several OpenStack control planes, each in its own namespace. They
// share one FRR namespace, because frr-k8s only reconciles FRRConfigurations in its
// own, so each control plane sees the others' configurations when it lists that
// namespace. Before the FRR namespace became operator configuration, a pre-4.20
// cluster could keep them apart by giving each control plane a different
// spec.frrConfigurationNamespace.
var _ = Describe("BGPConfiguration with several control planes", func() {
	var frrNS *corev1.Namespace
	var frrCfgNameA, frrCfgNameB types.NamespacedName
	var podNameA types.NamespacedName

	BeforeEach(func() {
		frrNS = th.CreateNamespace("openshift-frr-k8s-" + namespace)
		UseFRRNamespace(frrNS.Name)

		nodeFRRCfg := CreateFRRConfiguration(
			types.NamespacedName{Namespace: frrNS.Name, Name: "worker-0"},
			GetMetalLBFRRConfigurationSpec("worker-0"))
		Expect(nodeFRRCfg).To(Not(BeNil()))
		DeferCleanup(th.DeleteInstance, nodeFRRCfg)

		namespaceA := "cp-a-" + namespace
		namespaceB := "cp-b-" + namespace
		th.CreateNamespace(namespaceA)
		th.CreateNamespace(namespaceB)
		bgpReconciler.SetAllowedNamespaces([]string{namespaceA, namespaceB})

		for _, cpNamespace := range []string{namespaceA, namespaceB} {
			nad := th.CreateNAD(types.NamespacedName{Namespace: cpNamespace, Name: "internalapi"}, GetNADSpec())
			DeferCleanup(th.DeleteInstance, nad)

			bgpcfg := CreateBGPConfiguration(cpNamespace, GetBGPConfigurationSpec(""))
			DeferCleanup(th.DeleteInstance, bgpcfg)

			podName := types.NamespacedName{Namespace: cpNamespace, Name: uuid.New().String()}
			pod := th.CreatePod(podName, GetPodAnnotation(cpNamespace), GetPodSpec("worker-0"))
			th.SimulatePodPhaseRunning(podName)
			DeferCleanup(th.DeleteInstance, pod)

			frrCfgName := types.NamespacedName{
				Namespace: frrNS.Name,
				Name:      cpNamespace + "-" + podName.Name,
			}
			if cpNamespace == namespaceA {
				podNameA = podName
				frrCfgNameA = frrCfgName
			} else {
				frrCfgNameB = frrCfgName
			}
		}

		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, frrCfgNameA, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
			g.Expect(k8sClient.Get(ctx, frrCfgNameB, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
		}, timeout, interval).Should(Succeed())
	})

	It("should keep advertising both of them", func() {
		// Neither control plane may treat the other's FRRConfiguration as stale.
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, frrCfgNameA, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
			g.Expect(k8sClient.Get(ctx, frrCfgNameB, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
		}, timeout, interval).Should(Succeed())
	})

	It("should still remove its own stale FRRConfiguration without touching the other", func() {
		th.DeleteInstance(th.GetPod(podNameA))

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, frrCfgNameA, &frrk8sv1.FRRConfiguration{})
			g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
		}, timeout, interval).Should(Succeed())

		Expect(k8sClient.Get(ctx, frrCfgNameB, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
	})
})

// The specs below cover the containment added for CVE-2026-133354: a BGPConfiguration
// is a namespaced resource, but reconciling one makes the operator write BGP routing
// configuration into the cluster's FRR namespace with its own cluster-wide
// permissions. Nothing a user can put in a BGPConfiguration, or in a pod it reads, may
// decide where those writes go or what gets advertised.
var _ = Describe("BGPConfiguration containment", func() {
	var bgpcfgName types.NamespacedName
	var podName types.NamespacedName
	var podFrrName types.NamespacedName
	var frrNS *corev1.Namespace
	frrCfgNamespace := "openshift-frr-k8s"

	BeforeEach(func() {
		frrNS = th.CreateNamespace(frrCfgNamespace + "-" + namespace)
		UseFRRNamespace(frrNS.Name)

		// the per-node FRRConfiguration the operator clones neighbors and ASN from
		nodeFRRCfg := CreateFRRConfiguration(
			types.NamespacedName{Namespace: frrNS.Name, Name: "worker-0"},
			GetMetalLBFRRConfigurationSpec("worker-0"))
		Expect(nodeFRRCfg).To(Not(BeNil()))
		DeferCleanup(th.DeleteInstance, nodeFRRCfg)
	})

	When("a BGPConfiguration is created in a namespace the operator does not allow", func() {
		var tenantNamespace string

		BeforeEach(func() {
			tenantNamespace = "tenant-" + namespace
			th.CreateNamespace(tenantNamespace)

			nad := th.CreateNAD(types.NamespacedName{Namespace: tenantNamespace, Name: "internalapi"}, GetNADSpec())
			DeferCleanup(th.DeleteInstance, nad)

			bgpcfg := CreateBGPConfiguration(tenantNamespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()
			DeferCleanup(th.DeleteInstance, bgpcfg)

			podName = types.NamespacedName{Namespace: tenantNamespace, Name: uuid.New().String()}
			pod := createLabelledPod(
				podName,
				map[string]string{networkv1.PredictableIPLabel: "172.67.0.102"},
				GetPodAnnotation(tenantNamespace))
			DeferCleanup(th.DeleteInstance, pod)

			podFrrName = types.NamespacedName{
				Namespace: frrNS.Name,
				Name:      podName.Namespace + "-" + podName.Name,
			}
		})

		It("should not create any FRRConfiguration for its pods", func() {
			Consistently(func(g Gomega) {
				err := k8sClient.Get(ctx, podFrrName, &frrk8sv1.FRRConfiguration{})
				g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
			}, timeout, interval).Should(Succeed())
		})

		It("should report why it is being ignored", func() {
			th.ExpectCondition(
				bgpcfgName,
				ConditionGetterFunc(BGPConfigurationConditionGetter),
				condition.ReadyCondition,
				corev1.ConditionFalse,
			)

			Eventually(func(g Gomega) {
				readyCondition := GetBGPConfiguration(bgpcfgName).Status.Conditions.Get(condition.ReadyCondition)
				g.Expect(readyCondition).To(Not(BeNil()))
				g.Expect(readyCondition.Message).To(ContainSubstring(tenantNamespace))
				g.Expect(readyCondition.Message).To(ContainSubstring("BGP_ALLOWED_NAMESPACES"))
			}, timeout, interval).Should(Succeed())
		})

		It("should not block deletion of the BGPConfiguration", func() {
			bgpcfg := GetBGPConfiguration(bgpcfgName)
			Expect(k8sClient.Delete(ctx, bgpcfg)).Should(Succeed())

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, bgpcfgName, &networkv1.BGPConfiguration{})
				g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
			}, timeout, interval).Should(Succeed())
		})
	})

	When("a namespace stops being allowed after FRRConfigurations were created for it", func() {
		BeforeEach(func() {
			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())
			DeferCleanup(th.DeleteInstance, nad)

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()
			DeferCleanup(th.DeleteInstance, bgpcfg)

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			pod := createLabelledPod(podName, nil, GetPodAnnotation(namespace))
			DeferCleanup(th.DeleteInstance, pod)

			podFrrName = types.NamespacedName{
				Namespace: frrNS.Name,
				Name:      podName.Namespace + "-" + podName.Name,
			}

			// the FRRConfiguration exists before the namespace is disallowed
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, podFrrName, &frrk8sv1.FRRConfiguration{})).Should(Succeed())
			}, timeout, interval).Should(Succeed())
		})

		It("should withdraw the FRRConfigurations it had created", func() {
			// An operator upgrade that introduces the allowlist, or a change to it,
			// has to take the already advertised routes back down.
			bgpReconciler.SetAllowedNamespaces([]string{"some-other-namespace"})

			bgpcfg := GetBGPConfiguration(bgpcfgName)
			bgpcfg.Annotations = map[string]string{"trigger-reconcile": "true"}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Update(ctx, bgpcfg)).Should(Succeed())
			}, timeout, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, podFrrName, &frrk8sv1.FRRConfiguration{})
				g.Expect(k8s_errors.IsNotFound(err)).To(BeTrue())
			}, timeout, interval).Should(Succeed())

			// and release the finalizer, so the resource is not left undeletable
			Eventually(func(g Gomega) {
				g.Expect(GetBGPConfiguration(bgpcfgName).Finalizers).To(BeEmpty())
			}, timeout, interval).Should(Succeed())
		})
	})

	When("a pod carries a predictableip label that is not an IP address", func() {
		BeforeEach(func() {
			nad := th.CreateNAD(types.NamespacedName{Namespace: namespace, Name: "internalapi"}, GetNADSpec())
			DeferCleanup(th.DeleteInstance, nad)

			bgpcfg := CreateBGPConfiguration(namespace, GetBGPConfigurationSpec(""))
			bgpcfgName.Name = bgpcfg.GetName()
			bgpcfgName.Namespace = bgpcfg.GetNamespace()
			DeferCleanup(th.DeleteInstance, bgpcfg)

			podName = types.NamespacedName{Namespace: namespace, Name: uuid.New().String()}
			pod := createLabelledPod(
				podName,
				map[string]string{networkv1.PredictableIPLabel: "0.0.0.0_0"},
				GetPodAnnotation(namespace))
			DeferCleanup(th.DeleteInstance, pod)

			podFrrName = types.NamespacedName{
				Namespace: frrNS.Name,
				Name:      podName.Namespace + "-" + podName.Name,
			}
		})

		It("should advertise the network attachment addresses and nothing else", func() {
			Eventually(func(g Gomega) {
				frr := GetFRRConfiguration(podFrrName)
				g.Expect(frr).To(Not(BeNil()))
				g.Expect(frr.Spec.BGP.Routers[0].Prefixes).To(ConsistOf("172.17.0.40/32"))
			}, timeout, interval).Should(Succeed())
		})
	})
})
