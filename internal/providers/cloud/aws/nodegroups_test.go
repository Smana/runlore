// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	asgtypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"

	"github.com/Smana/runlore/internal/providers"
)

// taggedASG filters its groups the way DescribeAutoScalingGroups does, for the
// "tag-key" and "tag:<key>" filters. failOn names a filter whose query fails.
type taggedASG struct {
	groups        []asgtypes.AutoScalingGroup
	failOn        string
	activitiesErr error
}

func (f *taggedASG) DescribeAutoScalingGroups(_ context.Context, in *autoscaling.DescribeAutoScalingGroupsInput, _ ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	out := &autoscaling.DescribeAutoScalingGroupsOutput{}
	for _, filter := range in.Filters {
		if deref(filter.Name) == f.failOn {
			return nil, errors.New("AccessDenied")
		}
	}
	for _, g := range f.groups {
		keep := true
		for _, filter := range in.Filters {
			name := deref(filter.Name)
			keep = keep && slices.ContainsFunc(g.Tags, func(t asgtypes.TagDescription) bool {
				if name == "tag-key" {
					return slices.Contains(filter.Values, deref(t.Key))
				}
				return name == "tag:"+deref(t.Key) && slices.Contains(filter.Values, deref(t.Value))
			})
		}
		if keep {
			out.AutoScalingGroups = append(out.AutoScalingGroups, g)
		}
	}
	return out, nil
}

func (f *taggedASG) DescribeScalingActivities(_ context.Context, in *autoscaling.DescribeScalingActivitiesInput, _ ...func(*autoscaling.Options)) (*autoscaling.DescribeScalingActivitiesOutput, error) {
	if f.activitiesErr != nil {
		return nil, f.activitiesErr
	}
	return &autoscaling.DescribeScalingActivitiesOutput{Activities: []asgtypes.Activity{{
		StatusCode:  asgtypes.ScalingActivityStatusCodeFailed,
		Description: ptr("Launching into " + deref(in.AutoScalingGroupName)),
	}}}, nil
}

func taggedGroup(name string, tags ...string) asgtypes.AutoScalingGroup {
	g := asgtypes.AutoScalingGroup{AutoScalingGroupName: ptr(name)}
	for _, t := range tags {
		k, v, _ := strings.Cut(t, "=")
		g.Tags = append(g.Tags, asgtypes.TagDescription{Key: ptr(k), Value: ptr(v)})
	}
	return g
}

func healthOf(t *testing.T, asg asgAPI, maxEvents int) providers.LogResult {
	t.Helper()
	c := &Client{
		eks:         &fakeEKS{listPages: []*eks.ListNodegroupsOutput{ngPage("")}},
		asg:         asg,
		clusterName: "prod",
		maxEvents:   maxEvents,
	}
	lines, err := c.ResourceHealth(context.Background(), providers.Selector{}, providers.TimeWindow{})
	if err != nil {
		t.Fatalf("ResourceHealth: %v", err)
	}
	return lines
}

// EKS names a managed node group's ASG eks-<nodegroup>-<id>: the cluster name is
// only in its tags.
func TestASGManagedNodeGroup(t *testing.T) {
	lines := healthOf(t, &taggedASG{groups: []asgtypes.AutoScalingGroup{
		taggedGroup("eks-default-1a2b", "eks:cluster-name=prod", "kubernetes.io/cluster/prod=owned"),
		taggedGroup("eks-default-9f9f", "eks:cluster-name=staging", "kubernetes.io/cluster/staging=owned"),
	}}, 25)
	if countLines(lines, "ASG eks-default-1a2b:") != 1 || !linesContain(lines, "Launching into eks-default-1a2b") {
		t.Errorf("managed node group and its activities not shown: %v", lines)
	}
	if linesContain(lines, "eks-default-9f9f") {
		t.Errorf("another cluster's group shown: %v", lines)
	}
}

func TestASGSelfManagedNodeGroup(t *testing.T) {
	groups := []asgtypes.AutoScalingGroup{
		taggedGroup("eks-default-1a2b", "eks:cluster-name=prod", "kubernetes.io/cluster/prod=owned"),
		taggedGroup("workers-a", "kubernetes.io/cluster/prod=owned"),
		taggedGroup("workers-shared", "kubernetes.io/cluster/prod=shared"),
		taggedGroup("prod-named-but-untagged"),
	}
	lines := healthOf(t, &taggedASG{groups: groups}, 25)
	for _, name := range []string{"eks-default-1a2b", "workers-a", "workers-shared"} {
		if n := countLines(lines, "ASG "+name+":"); n != 1 {
			t.Errorf("ASG %s shown %d times, want once: %v", name, n, lines)
		}
	}
	if linesContain(lines, "untagged") {
		t.Errorf("a group without a cluster tag is shown: %v", lines)
	}

	capped := healthOf(t, &taggedASG{groups: groups}, 2)
	if countLines(capped, "instances=") != 2 || !linesContain(capped, "ASGs truncated at 2") {
		t.Errorf("merged groups not capped: %v", capped)
	}
}

func TestASGQueryFailureIsSaid(t *testing.T) {
	groups := []asgtypes.AutoScalingGroup{
		taggedGroup("eks-default-1a2b", "eks:cluster-name=prod"),
		taggedGroup("workers-a", "kubernetes.io/cluster/prod=owned"),
	}
	for failOn, kept := range map[string]string{"tag-key": "eks-default-1a2b", "tag:eks:cluster-name": "workers-a"} {
		lines := healthOf(t, &taggedASG{groups: groups, failOn: failOn}, 25)
		if !linesContain(lines, "ASG "+kept+":") || !linesContain(lines, "asg: describe failed") {
			t.Errorf("%s fails: want %s and the error: %v", failOn, kept, lines)
		}
	}
}

func TestASGActivitiesFailureIsSaid(t *testing.T) {
	lines := healthOf(t, &taggedASG{
		groups:        []asgtypes.AutoScalingGroup{taggedGroup("eks-default-1a2b", "eks:cluster-name=prod")},
		activitiesErr: errors.New("Throttling"),
	}, 25)
	if !linesContain(lines, "activities not read: Throttling") {
		t.Errorf("unread activities not said: %v", lines)
	}
}
