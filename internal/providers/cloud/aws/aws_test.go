// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/cloudtrail"
	cttypes "github.com/aws/aws-sdk-go-v2/service/cloudtrail/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"

	"github.com/Smana/runlore/internal/providers"
)

type fakeCT struct {
	// pages are returned in order; a page's NextToken (set by the test) drives the
	// paginator to the next page. in/tokens record what the paginator sent.
	pages  []*cloudtrail.LookupEventsOutput
	call   int
	in     *cloudtrail.LookupEventsInput
	tokens []string // NextToken seen on each call ("" for the first)
}

func (f *fakeCT) LookupEvents(_ context.Context, in *cloudtrail.LookupEventsInput, _ ...func(*cloudtrail.Options)) (*cloudtrail.LookupEventsOutput, error) {
	f.in = in
	tok := ""
	if in.NextToken != nil {
		tok = *in.NextToken
	}
	f.tokens = append(f.tokens, tok)
	out := f.pages[f.call]
	f.call++
	return out, nil
}

// ctEvent is a small helper to build a CloudTrail event at time t.
func ctEvent(id, name string, t time.Time) cttypes.Event {
	return cttypes.Event{
		EventId: ptr(id), EventName: ptr(name),
		EventSource: ptr("autoscaling.amazonaws.com"), Username: ptr("karpenter"), EventTime: ptr(t),
		Resources: []cttypes.Resource{{ResourceType: ptr("AWS::EC2::Instance"), ResourceName: ptr("i-" + id)}},
	}
}

// countTruncated reports how many sentinel (truncation) changes are present.
func countTruncated(changes []providers.Change) int {
	n := 0
	for _, c := range changes {
		if c.Workload.Kind == "(truncated)" {
			n++
		}
	}
	return n
}

func TestCloudChangesPagination(t *testing.T) {
	t0 := time.Date(2026, 6, 21, 8, 12, 0, 0, time.UTC)

	tests := []struct {
		name          string
		pages         []*cloudtrail.LookupEventsOutput
		maxEvents     int
		wantReal      int  // real (non-sentinel) changes
		wantTruncated bool // a sentinel appended
	}{
		{
			name: "under cap across two pages — all returned, no sentinel",
			pages: []*cloudtrail.LookupEventsOutput{
				{Events: []cttypes.Event{ctEvent("1", "A", t0), ctEvent("2", "B", t0.Add(-time.Minute))}, NextToken: ptr("page2")},
				{Events: []cttypes.Event{ctEvent("3", "C", t0.Add(-2*time.Minute))}},
			},
			maxEvents:     25,
			wantReal:      3,
			wantTruncated: false,
		},
		{
			name: "over cap — capped + sentinel",
			pages: []*cloudtrail.LookupEventsOutput{
				{Events: []cttypes.Event{ctEvent("1", "A", t0), ctEvent("2", "B", t0.Add(-time.Minute))}, NextToken: ptr("page2")},
				{Events: []cttypes.Event{ctEvent("3", "C", t0.Add(-2*time.Minute)), ctEvent("4", "D", t0.Add(-3*time.Minute))}},
			},
			maxEvents:     2,
			wantReal:      2,
			wantTruncated: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ct := &fakeCT{pages: tc.pages}
			c := &Client{ct: ct, maxEvents: tc.maxEvents}

			changes, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
			if err != nil {
				t.Fatalf("CloudChanges: %v", err)
			}
			truncated := countTruncated(changes)
			realCount := len(changes) - truncated
			if realCount != tc.wantReal {
				t.Fatalf("real changes = %d, want %d (total %d)", realCount, tc.wantReal, len(changes))
			}
			if tc.wantTruncated {
				if truncated != 1 {
					t.Fatalf("want exactly 1 sentinel, got %d", truncated)
				}
				last := changes[len(changes)-1]
				if last.Workload.Kind != "(truncated)" {
					t.Fatalf("sentinel must be last; last = %+v", last)
				}
				if !strings.Contains(last.Workload.Name, "truncated at 2") {
					t.Fatalf("sentinel message = %q, want it to mention the cap", last.Workload.Name)
				}
				// The paginator must have followed the first page's NextToken.
				if len(ct.tokens) < 2 || ct.tokens[1] != "page2" {
					t.Fatalf("expected second call to carry NextToken=page2, tokens=%v", ct.tokens)
				}
			} else if truncated != 0 {
				t.Fatalf("did not expect a sentinel, got %d", truncated)
			}
		})
	}
}

func TestCloudChanges(t *testing.T) {
	t0 := time.Date(2026, 6, 21, 8, 12, 0, 0, time.UTC)
	ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: []cttypes.Event{
		{
			EventId: ptr("evt-1"), EventName: ptr("TerminateInstanceInAutoScalingGroup"),
			EventSource: ptr("autoscaling.amazonaws.com"), Username: ptr("karpenter"), EventTime: ptr(t0),
			Resources: []cttypes.Resource{{ResourceType: ptr("AWS::EC2::Instance"), ResourceName: ptr("i-0abc")}},
			ReadOnly:  ptr("false"),
		},
	}}}}
	c := &Client{ct: ct, maxEvents: 25}

	changes, err := c.CloudChanges(context.Background(), providers.Selector{Name: "i-0abc"}, providers.TimeWindow{Start: t0.Add(-time.Hour), End: t0}, providers.CloudChangeFilter{})
	if err != nil {
		t.Fatalf("CloudChanges: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("want 1 change, got %d", len(changes))
	}
	ch := changes[0]
	if ch.Engine != providers.EngineAWS || ch.Type != providers.ChangeCloudAPI {
		t.Fatalf("unexpected engine/type: %+v", ch)
	}
	if ch.Workload.Kind != "AWS::EC2::Instance" || ch.Workload.Name != "i-0abc" {
		t.Fatalf("unexpected workload: %+v", ch.Workload)
	}
	if ch.ManagedBy != "autoscaling.amazonaws.com" || ch.ToRev != "evt-1" {
		t.Fatalf("unexpected source attribution: %+v", ch)
	}
	if ch.Source.Path != "TerminateInstanceInAutoScalingGroup by karpenter" {
		t.Fatalf("unexpected rendered event: %q", ch.Source.Path)
	}
	// Resource-scoped query must send exactly ONE attribute (ResourceName), not two.
	// The CloudTrail API rejects multi-attribute requests ("currently the list can
	// contain only one item").
	if len(ct.in.LookupAttributes) != 1 {
		t.Fatalf("expected exactly 1 LookupAttribute (ResourceName), got %+v", ct.in.LookupAttributes)
	}
	if ct.in.LookupAttributes[0].AttributeKey != cttypes.LookupAttributeKeyResourceName {
		t.Fatalf("expected ResourceName attribute key, got %v", ct.in.LookupAttributes[0].AttributeKey)
	}
}

// TestCloudChangesUnscoped asserts that an unscoped query (no selector name) sends
// a single ReadOnly=false attribute so mutating-only filtering is done server-side.
func TestCloudChangesUnscoped(t *testing.T) {
	t0 := time.Date(2026, 6, 21, 8, 12, 0, 0, time.UTC)
	ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: []cttypes.Event{
		ctEvent("e1", "RunInstances", t0),
	}}}}
	c := &Client{ct: ct, maxEvents: 25}

	_, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
	if err != nil {
		t.Fatalf("CloudChanges: %v", err)
	}
	// Unscoped: exactly ONE attribute, ReadOnly=false.
	if len(ct.in.LookupAttributes) != 1 {
		t.Fatalf("expected exactly 1 LookupAttribute (ReadOnly), got %+v", ct.in.LookupAttributes)
	}
	if ct.in.LookupAttributes[0].AttributeKey != cttypes.LookupAttributeKeyReadOnly {
		t.Fatalf("expected ReadOnly attribute key, got %v", ct.in.LookupAttributes[0].AttributeKey)
	}
	if deref(ct.in.LookupAttributes[0].AttributeValue) != "false" {
		t.Fatalf("expected ReadOnly=false, got %q", deref(ct.in.LookupAttributes[0].AttributeValue))
	}
}

// TestCloudChangesResourceScopedFiltersReadOnly asserts that read-only events
// (e.g. Describe* calls) returned by a resource-scoped CloudTrail query are
// dropped client-side, since the API cannot filter by ReadOnly when scoped by
// ResourceName.
func TestCloudChangesResourceScopedFiltersReadOnly(t *testing.T) {
	t0 := time.Date(2026, 6, 21, 8, 12, 0, 0, time.UTC)
	ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: []cttypes.Event{
		{
			EventId: ptr("w1"), EventName: ptr("RunInstances"),
			EventSource: ptr("ec2.amazonaws.com"), Username: ptr("user"), EventTime: ptr(t0),
			ReadOnly: ptr("false"), // mutating — must be kept
		},
		{
			EventId: ptr("r1"), EventName: ptr("DescribeInstances"),
			EventSource: ptr("ec2.amazonaws.com"), Username: ptr("user"), EventTime: ptr(t0.Add(-time.Minute)),
			ReadOnly: ptr("true"), // read-only — must be filtered out client-side
		},
	}}}}
	c := &Client{ct: ct, maxEvents: 25}

	changes, err := c.CloudChanges(context.Background(), providers.Selector{Name: "i-0abc"}, providers.TimeWindow{}, providers.CloudChangeFilter{})
	if err != nil {
		t.Fatalf("CloudChanges: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("want 1 change (mutating only), got %d: %v", len(changes), changes)
	}
	if changes[0].ToRev != "w1" {
		t.Fatalf("expected the mutating event w1, got %q", changes[0].ToRev)
	}
}

// TestCloudChangesErrorCode asserts that a failed CloudTrail event carrying an
// errorCode in the raw JSON payload renders a FAILED suffix in Source.Path so the
// model can see that the call (e.g. RunInstances → InsufficientInstanceCapacity)
// did not succeed.
func TestCloudChangesErrorCode(t *testing.T) {
	t0 := time.Date(2026, 6, 21, 8, 12, 0, 0, time.UTC)
	rawJSON := `{"errorCode":"InsufficientInstanceCapacity","errorMessage":"no capacity"}`
	ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: []cttypes.Event{
		{
			EventId: ptr("evt-fail"), EventName: ptr("RunInstances"),
			EventSource: ptr("ec2.amazonaws.com"), Username: ptr("karpenter"), EventTime: ptr(t0),
			ReadOnly:        ptr("false"),
			CloudTrailEvent: ptr(rawJSON),
		},
	}}}}
	c := &Client{ct: ct, maxEvents: 25}

	changes, err := c.CloudChanges(context.Background(), providers.Selector{Name: "i-0abc"}, providers.TimeWindow{}, providers.CloudChangeFilter{})
	if err != nil {
		t.Fatalf("CloudChanges: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("want 1 change, got %d", len(changes))
	}
	path := changes[0].Source.Path
	if !strings.Contains(path, "FAILED: InsufficientInstanceCapacity") {
		t.Fatalf("expected FAILED suffix with errorCode, got %q", path)
	}
	if !strings.Contains(path, "no capacity") {
		t.Fatalf("expected errorMessage in path, got %q", path)
	}
}

func TestNewWithConfig(t *testing.T) {
	cfg := aws.Config{Region: "eu-central-1"}
	c := NewWithConfig(cfg, "prod-eks")
	if c == nil {
		t.Fatal("NewWithConfig returned nil")
	}
	if c.clusterName != "prod-eks" {
		t.Errorf("clusterName = %q, want %q", c.clusterName, "prod-eks")
	}
	if c.maxEvents != defaultMaxEvents {
		t.Errorf("maxEvents = %d, want %d", c.maxEvents, defaultMaxEvents)
	}

	ct, ok := c.ct.(*cloudtrail.Client)
	if !ok || ct == nil {
		t.Fatalf("ct = %T, want non-nil *cloudtrail.Client", c.ct)
	}
	if got := ct.Options().Region; got != "eu-central-1" {
		t.Errorf("cloudtrail region = %q, want %q", got, "eu-central-1")
	}

	ec2Client, ok := c.ec2.(*ec2.Client)
	if !ok || ec2Client == nil {
		t.Fatalf("ec2 = %T, want non-nil *ec2.Client", c.ec2)
	}
	if got := ec2Client.Options().Region; got != "eu-central-1" {
		t.Errorf("ec2 region = %q, want %q", got, "eu-central-1")
	}

	asgClient, ok := c.asg.(*autoscaling.Client)
	if !ok || asgClient == nil {
		t.Fatalf("asg = %T, want non-nil *autoscaling.Client", c.asg)
	}
	if got := asgClient.Options().Region; got != "eu-central-1" {
		t.Errorf("autoscaling region = %q, want %q", got, "eu-central-1")
	}

	eksClient, ok := c.eks.(*eks.Client)
	if !ok || eksClient == nil {
		t.Fatalf("eks = %T, want non-nil *eks.Client", c.eks)
	}
	if got := eksClient.Options().Region; got != "eu-central-1" {
		t.Errorf("eks region = %q, want %q", got, "eu-central-1")
	}
}
