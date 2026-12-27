// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"encoding/json"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
)

// The manifest a user applies: no defaults, and quantities in the spelling they typed.
const appliedDeployment = `{"spec":{
  "replicas":1,
  "selector":{"matchLabels":{"app":"web"}},
  "template":{"metadata":{"creationTimestamp":null,"labels":{"app":"web"}},"spec":{
    "hostNetwork":false,
    "initContainers":[],
    "containers":[
      {"name":"web","image":"nginx:1.27","ports":[{"containerPort":8080}],
       "env":[{"name":"MODE","value":"prod"}],
       "resources":{"requests":{"cpu":"1000m","memory":"1024Mi"},"limits":{"cpu":2}}},
      {"name":"proxy","image":"envoy:1.30"}]}}}}`

// The same Deployment as the API server returns it, with the defaults filled in.
const liveDeployment = `{"spec":{
  "replicas":1,"revisionHistoryLimit":10,"progressDeadlineSeconds":600,
  "selector":{"matchLabels":{"app":"web"}},
  "strategy":{"type":"RollingUpdate"},
  "template":{"metadata":{"labels":{"app":"web"}},"spec":{
    "restartPolicy":"Always","dnsPolicy":"ClusterFirst","schedulerName":"default-scheduler",
    "containers":[
      {"name":"web","image":"nginx:1.27","imagePullPolicy":"IfNotPresent",
       "terminationMessagePath":"/dev/termination-log","terminationMessagePolicy":"File",
       "ports":[{"containerPort":8080,"protocol":"TCP"}],
       "env":[{"name":"MODE","value":"prod"}],
       "resources":{"requests":{"cpu":"1","memory":"1Gi"},"limits":{"cpu":"2"}}},
      {"name":"proxy","image":"envoy:1.30","imagePullPolicy":"IfNotPresent"}]}}}}`

// TestLastAppliedDriftIgnoresServerDefaults: the API server adds defaults inside every
// container and rewrites quantities. Neither is an edit. Reporting one made RunLore blame
// a "manual out-of-band edit" that never happened.
func TestLastAppliedDriftIgnoresServerDefaults(t *testing.T) {
	tests := []struct {
		name     string
		old, new string // one replacement in the live object
		drifted  bool
	}{
		{name: "untouched since the apply"},
		{name: "image changed", old: `"image":"nginx:1.27"`, new: `"image":"nginx:1.99"`, drifted: true},
		{name: "second container changed", old: `"image":"envoy:1.30"`, new: `"image":"envoy:1.31"`, drifted: true},
		{name: "replicas changed", old: `"replicas":1`, new: `"replicas":5`, drifted: true},
		{name: "quantity changed", old: `"memory":"1Gi"`, new: `"memory":"2Gi"`, drifted: true},
		{name: "env value changed", old: `"value":"prod"`, new: `"value":"dev"`, drifted: true},
		{name: "applied env removed", old: `"env":[{"name":"MODE","value":"prod"}],`, new: ``, drifted: true},
		{name: "container added", old: `"containers":[`, new: `"containers":[{"name":"extra","image":"x:1"},`, drifted: true},
		{name: "false turned to true", old: `"restartPolicy":"Always"`, new: `"restartPolicy":"Always","hostNetwork":true`, drifted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.old != "" && strings.Count(liveDeployment, tt.old) != 1 {
				t.Fatalf("%q must occur once in the live object", tt.old)
			}
			var live appsv1.Deployment
			if err := json.Unmarshal([]byte(strings.Replace(liveDeployment, tt.old, tt.new, 1)), &live); err != nil {
				t.Fatal(err)
			}
			v, _ := lastAppliedDrift(ownerMeta{
				kind: "Deployment", name: "web",
				annotations: map[string]string{lastAppliedAnnotation: appliedDeployment},
				spec:        live.Spec,
			})
			if got := v != nil && v.Drifted; got != tt.drifted {
				t.Errorf("drifted = %v, want %v (%+v)", got, tt.drifted, v)
			}
		})
	}
}
