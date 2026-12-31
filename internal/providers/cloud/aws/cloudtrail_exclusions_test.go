// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudtrail"
	cttypes "github.com/aws/aws-sdk-go-v2/service/cloudtrail/types"

	"github.com/Smana/runlore/internal/providers"
)

func TestCloudChangesExcludeEventNamesPaging(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	t.Run("pages past excluded events until 25 relevant + truncation sentinel", func(t *testing.T) {
		// Page 1: 20 excluded + 10 relevant
		// Page 2: 20 excluded + 15 relevant (now at exactly 25 — must keep paging!)
		// Page 3: 10 excluded + 2 relevant (26th triggers truncation sentinel)
		// Page 4: must not be fetched once >25 collected.
		var pages []*cloudtrail.LookupEventsOutput
		idx := 0
		makeBatch := func(nNoise, nRelevant int, next string) *cloudtrail.LookupEventsOutput {
			var evs []cttypes.Event
			for range nNoise {
				idx++
				evs = append(evs, ctEvent(fmt.Sprintf("noise-%d", idx), "PutMetricAlarm", t0.Add(-time.Duration(idx)*time.Second)))
			}
			for range nRelevant {
				idx++
				evs = append(evs, ctEvent(fmt.Sprintf("rel-%d", idx), "UpdateService", t0.Add(-time.Duration(idx)*time.Second)))
			}
			out := &cloudtrail.LookupEventsOutput{Events: evs}
			if next != "" {
				out.NextToken = ptr(next)
			}
			return out
		}
		pages = append(pages,
			makeBatch(20, 10, "p2"),
			makeBatch(20, 15, "p3"),
			makeBatch(10, 2, "p4"),
			makeBatch(5, 5, ""),
		)

		ct := &fakeCT{pages: pages}
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"PutMetricAlarm"}, nil))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if ct.call != 3 {
			t.Fatalf("LookupEvents calls = %d, want 3 (stopped once 26th relevant found)", ct.call)
		}
		trunc := countTruncated(got)
		if trunc != 1 {
			t.Fatalf("want 1 truncation sentinel, got %d", trunc)
		}
		realCount := len(got) - trunc
		if realCount != defaultMaxEvents {
			t.Fatalf("real events = %d, want %d", realCount, defaultMaxEvents)
		}
		for _, ch := range got {
			if providers.IsChangeNote(ch) {
				if !strings.Contains(ch.Workload.Name, "truncated at 25") {
					t.Errorf("unexpected note: %q", ch.Workload.Name)
				}
				continue
			}
			if strings.Contains(ch.Source.Path, "PutMetricAlarm") {
				t.Errorf("excluded event leaked through: %q", ch.Source.Path)
			}
		}
	})

	t.Run("exact 25 relevant events with only excluded events on final page is not truncated", func(t *testing.T) {
		var p1, p2 []cttypes.Event
		for i := range 25 {
			p1 = append(p1, ctEvent(fmt.Sprintf("rel-%d", i), "UpdateService", t0.Add(-time.Duration(i)*time.Second)))
		}
		for i := range 10 {
			p2 = append(p2, ctEvent(fmt.Sprintf("noise-%d", i), "PutMetricAlarm", t0.Add(-time.Duration(100+i)*time.Second)))
		}
		ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{
			{Events: p1, NextToken: ptr("p2")},
			{Events: p2},
		}}
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"PutMetricAlarm"}, nil))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if ct.call != 2 {
			t.Fatalf("LookupEvents calls = %d, want 2 (must check page 2 for 26th relevant event)", ct.call)
		}
		if trunc := countTruncated(got); trunc != 0 {
			t.Fatalf("want 0 sentinels when only 25 relevant events exist, got %d: %+v", trunc, got)
		}
		if len(got) != 25 {
			t.Fatalf("events = %d, want 25", len(got))
		}
	})

	t.Run("event name matching is exact and case-sensitive", func(t *testing.T) {
		ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: []cttypes.Event{
			ctEvent("1", "PutMetricAlarm", t0),
			ctEvent("2", "putmetricalarm", t0.Add(-time.Second)),
			ctEvent("3", "PutMetricAlarmExtra", t0.Add(-2*time.Second)),
		}}}}
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"PutMetricAlarm"}, nil))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d events, want 2: %+v", len(got), got)
		}
		if containsPath(got, "PutMetricAlarm by") {
			t.Errorf("exact match PutMetricAlarm should have been excluded: %+v", got)
		}
	})
}

func TestCloudChangesExcludePrincipals(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	makeEvent := func(id, name, username, rawJSON string) cttypes.Event {
		return cttypes.Event{
			EventId:         ptr(id),
			EventName:       ptr(name),
			EventSource:     ptr("ec2.amazonaws.com"),
			Username:        ptr(username),
			EventTime:       ptr(t0),
			ReadOnly:        ptr("false"),
			CloudTrailEvent: ptr(rawJSON),
		}
	}

	events := []cttypes.Event{
		// 1. AssumedRole (IRSA/Pod Identity): ev.Username is random session ID,
		// role name is in sessionContext.sessionIssuer.userName.
		makeEvent("e1", "CreateTags", "1700000000000000000",
			`{"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111122223333:assumed-role/unrelated-arn/1700000000000000000","sessionContext":{"sessionIssuer":{"type":"Role","userName":"karpenter-controller-prod"}}}}`),
		// 2. AssumedRole where only userIdentity.arn has :assumed-role/<role>/<session>.
		makeEvent("e2", "CreateTags", "botocore-session-99999",
			`{"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111122223333:assumed-role/ebs-csi-driver-role/botocore-session-99999"}}`),
		// 3. Direct IAM role ARN (:role/<role> and :role/<path>/<role>).
		makeEvent("e3", "ModifyVolume", "sess-abc",
			`{"userIdentity":{"type":"IAMUser","arn":"arn:aws:iam::111122223333:role/service-role/aws-load-balancer-controller"}}`),
		// 4. userIdentity.userName match.
		makeEvent("e4", "PutParameter", "other-user",
			`{"userIdentity":{"type":"IAMUser","userName":"ci-bot-sync"}}`),
		// 5. userIdentity.invokedBy match.
		makeEvent("e5", "TerminateInstances", "",
			`{"userIdentity":{"type":"AWSService","invokedBy":"autoscaling.amazonaws.com"}}`),
		// 6. ev.Username direct match (no CloudTrailEvent JSON).
		{
			EventId: ptr("e6"), EventName: ptr("CreateTags"), EventSource: ptr("ec2.amazonaws.com"),
			Username: ptr("direct-noise-user"), EventTime: ptr(t0), ReadOnly: ptr("false"),
		},
		// 7. Relevant failed event from an allowed human role — must survive AND preserve errorCode!
		makeEvent("e7", "DeleteSecurityGroup", "smana-session",
			`{"errorCode":"DependencyViolation","errorMessage":"resource has a dependent object","userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111122223333:assumed-role/platform-admin/smana-session","sessionContext":{"sessionIssuer":{"type":"Role","userName":"platform-admin"}}}}`),
	}

	ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: events}}}
	c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
		WithCloudTrailExclusions(nil, []string{
			"karpenter-*",
			"ebs-csi-*",
			"aws-load-balancer-*",
			"ci-bot-*",
			"autoscaling.amazonaws.com",
			"direct-noise-*",
		}))
	c.ct = ct

	got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
	if err != nil {
		t.Fatalf("CloudChanges: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d events, want only e7: %+v", len(got), got)
	}
	if got[0].ToRev != "e7" {
		t.Fatalf("got event %q, want e7", got[0].ToRev)
	}
	if !strings.Contains(got[0].Source.Path, "FAILED: DependencyViolation") {
		t.Errorf("kept event lost errorCode from single JSON unmarshal: %q", got[0].Source.Path)
	}
}

func TestCloudChangesExclusionsScanBudget(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	t.Run("20-page cap stops scanning excluded events and returns clear note on 0 events", func(t *testing.T) {
		pages := make([]*cloudtrail.LookupEventsOutput, 0, 50)
		for i := range 50 {
			pages = append(pages, &cloudtrail.LookupEventsOutput{
				Events:    []cttypes.Event{ctEvent(fmt.Sprintf("n-%d", i), "PutMetricAlarm", t0)},
				NextToken: ptr("more"),
			})
		}
		ct := &fakeCT{pages: pages}
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"PutMetricAlarm"}, nil))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if ct.call != maxFailureScanPages {
			t.Fatalf("LookupEvents calls = %d, want %d", ct.call, maxFailureScanPages)
		}
		if len(got) != 1 || !providers.IsChangeNote(got[0]) {
			t.Fatalf("want single bounded-scan note row, got %+v", got)
		}
		note := got[0].Workload.Name
		if !strings.Contains(note, "20") || !strings.Contains(note, "excluded") {
			t.Errorf("note should explain 20 CloudTrail pages of excluded events, got %q", note)
		}
		if strings.Contains(note, "truncated at") {
			t.Errorf("bounded-scan note must not reuse truncation wording: %q", note)
		}
	})

	t.Run("complete scan finishing on page 20 emits no bounded-scan note", func(t *testing.T) {
		pages := make([]*cloudtrail.LookupEventsOutput, 0, maxFailureScanPages)
		for i := range maxFailureScanPages - 1 {
			pages = append(pages, &cloudtrail.LookupEventsOutput{
				Events:    []cttypes.Event{ctEvent(fmt.Sprintf("n-%d", i), "PutMetricAlarm", t0)},
				NextToken: ptr("more"),
			})
		}
		pages = append(pages, &cloudtrail.LookupEventsOutput{
			Events: []cttypes.Event{ctEvent("keep", "DeleteSecret", t0)},
		})
		ct := &fakeCT{pages: pages}
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"PutMetricAlarm"}, nil))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if countTruncated(got) != 0 {
			t.Errorf("complete scan on page 20 must not emit note: %+v", got)
		}
		if len(got) != 1 || got[0].ToRev != "keep" {
			t.Errorf("want single kept event, got %+v", got)
		}
	})

	t.Run("failed_only combined with exclusions emits combined bounded-scan note", func(t *testing.T) {
		pages := make([]*cloudtrail.LookupEventsOutput, 0, maxFailureScanPages+1)
		for i := range maxFailureScanPages + 1 {
			pages = append(pages, &cloudtrail.LookupEventsOutput{
				Events: []cttypes.Event{
					ctEvent(fmt.Sprintf("n-%d", i), "PutMetricAlarm", t0),
					ctEvent(fmt.Sprintf("ok-%d", i), "UpdateService", t0),
				},
				NextToken: ptr("more"),
			})
		}
		ct := &fakeCT{pages: pages}
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"PutMetricAlarm"}, nil))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{FailedOnly: true})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if ct.call != maxFailureScanPages {
			t.Fatalf("LookupEvents calls = %d, want %d", ct.call, maxFailureScanPages)
		}
		if len(got) != 1 || !providers.IsChangeNote(got[0]) {
			t.Fatalf("want single bounded-scan note row, got %+v", got)
		}
		if !strings.Contains(got[0].Workload.Name, "successful or excluded events") {
			t.Errorf("want combined bounded-scan note, got %q", got[0].Workload.Name)
		}
	})
}

func TestRoleFromARN(t *testing.T) {
	for _, tc := range []struct {
		arn  string
		want string
	}{
		{"arn:aws:sts::111122223333:assumed-role/karpenter-controller/1700000000", "karpenter-controller"},
		{"arn:aws-us-gov:sts::111122223333:assumed-role/karpenter-gov/sess-1", "karpenter-gov"},
		{"arn:aws-cn:sts::111122223333:assumed-role/karpenter-cn/sess-1", "karpenter-cn"},
		{"arn:aws:iam::111122223333:role/eks-node-role", "eks-node-role"},
		{"arn:aws-cn:iam::111122223333:role/service-role/aws-load-balancer-controller", "aws-load-balancer-controller"},
		{"arn:aws-us-gov:iam::111122223333:role/path/nested/my-role", "my-role"},
		{"arn:aws:sts::111122223333:federated-user/bob", ""},
		{"arn:aws:iam::111122223333:user/alice", ""},
		{"arn:aws:iam::111122223333:root", ""},
		{"", ""},
	} {
		if got := roleFromARN(tc.arn); got != tc.want {
			t.Errorf("roleFromARN(%q) = %q, want %q", tc.arn, got, tc.want)
		}
	}
}

func TestCloudChangesExclusionsEdgeCases(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	t.Run("nil fields and invalid JSON degrade safely with principal exclusions", func(t *testing.T) {
		ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: []cttypes.Event{
			{}, // all nil pointers
			{
				EventId:         ptr("bad-json"),
				EventName:       ptr("DeleteSecret"),
				EventSource:     ptr("secretsmanager.amazonaws.com"),
				EventTime:       ptr(t0),
				ReadOnly:        ptr("false"),
				CloudTrailEvent: ptr("{not valid json"),
			},
			{
				EventId:         ptr("gov-excluded"),
				EventName:       ptr("CreateTags"),
				EventSource:     ptr("ec2.amazonaws.com"),
				EventTime:       ptr(t0),
				ReadOnly:        ptr("false"),
				CloudTrailEvent: ptr(`{"userIdentity":{"type":"AssumedRole","arn":"arn:aws-us-gov:sts::111122223333:assumed-role/karpenter-gov/sess"}}`),
			},
			{
				EventId:         ptr("fed-kept"),
				EventName:       ptr("UpdateService"),
				EventSource:     ptr("ecs.amazonaws.com"),
				EventTime:       ptr(t0),
				ReadOnly:        ptr("false"),
				CloudTrailEvent: ptr(`{"userIdentity":{"type":"FederatedUser","arn":"arn:aws:sts::111122223333:federated-user/bob","userName":"bob"}}`),
			},
		}}}}
		c := NewWithConfig(aws.Config{Region: "us-gov-west-1"}, "prod",
			WithCloudTrailExclusions(nil, []string{"karpenter-*"}))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("got %d events, want 3 (nil, bad-json, fed-kept): %+v", len(got), got)
		}
		for _, ch := range got {
			if ch.ToRev == "gov-excluded" {
				t.Errorf("gov-excluded should have been filtered out")
			}
		}
	})

	t.Run("failed_only combined with exclusions keeps only non-excluded failed calls", func(t *testing.T) {
		ct := &fakeCT{pages: []*cloudtrail.LookupEventsOutput{{Events: []cttypes.Event{
			// Failed call from excluded event name -> skipped
			{
				EventId: ptr("e1"), EventName: ptr("PutMetricAlarm"), EventSource: ptr("monitoring.amazonaws.com"),
				EventTime: ptr(t0), ReadOnly: ptr("false"),
				CloudTrailEvent: ptr(`{"errorCode":"AccessDenied","errorMessage":"denied"}`),
			},
			// Failed call from excluded principal -> skipped
			{
				EventId: ptr("e2"), EventName: ptr("RunInstances"), EventSource: ptr("ec2.amazonaws.com"),
				EventTime: ptr(t0), ReadOnly: ptr("false"),
				CloudTrailEvent: ptr(`{"errorCode":"InsufficientInstanceCapacity","userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111122223333:assumed-role/karpenter-controller/s1"}}`),
			},
			// Successful call from allowed principal -> skipped by FailedOnly
			{
				EventId: ptr("e3"), EventName: ptr("UpdateService"), EventSource: ptr("ecs.amazonaws.com"),
				EventTime: ptr(t0), ReadOnly: ptr("false"),
				CloudTrailEvent: ptr(`{"userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111122223333:assumed-role/platform-admin/s2"}}`),
			},
			// Failed call from allowed principal -> kept
			{
				EventId: ptr("e4"), EventName: ptr("DeleteSecret"), EventSource: ptr("secretsmanager.amazonaws.com"),
				EventTime: ptr(t0), ReadOnly: ptr("false"),
				CloudTrailEvent: ptr(`{"errorCode":"AccessDenied","errorMessage":"not allowed","userIdentity":{"type":"AssumedRole","arn":"arn:aws:sts::111122223333:assumed-role/platform-admin/s2"}}`),
			},
		}}}}
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"PutMetricAlarm"}, []string{"karpenter-*"}))
		c.ct = ct

		got, err := c.CloudChanges(context.Background(), providers.Selector{}, providers.TimeWindow{}, providers.CloudChangeFilter{FailedOnly: true})
		if err != nil {
			t.Fatalf("CloudChanges: %v", err)
		}
		if len(got) != 1 || got[0].ToRev != "e4" {
			t.Fatalf("want only e4, got %+v", got)
		}
	})

	t.Run("whitespace around exclusion entries is trimmed", func(t *testing.T) {
		c := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{" PutMetricAlarm ", "   "}, []string{" karpenter-* ", "\t"}))
		if !c.eventNameExcluded("PutMetricAlarm") {
			t.Errorf("expected trimmed PutMetricAlarm to be excluded")
		}
		if !c.matchesExcludedPrincipal("karpenter-controller") {
			t.Errorf("expected trimmed karpenter-* to match")
		}
		empty := NewWithConfig(aws.Config{Region: "eu-west-1"}, "prod",
			WithCloudTrailExclusions([]string{"  "}, []string{"\t"}))
		if empty.hasExclusions() {
			t.Errorf("whitespace-only exclusions must not enable hasExclusions")
		}
	})
}
