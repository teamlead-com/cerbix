package domain

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

// FR-041c owner answer O1: a fallback sent from outside the outbox rebuilds the event's ordinary
// message from the stored event, with the very functions the outbox builds it with — per topic, the
// same value byte for byte; a topic that never reaches a phone channel, or a monitor's topic without its
// monitor, has none.
func TestOutboxEventMessageIsTheTopicsOwn(t *testing.T) {
	m := Monitor{ID: "m1", Name: "payments-api", ProjectID: "p1"}
	first := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
	transition := MonitorTransition{MonitorID: "m1", Prev: StatusDown, Cur: StatusUp, Seq: 4,
		RecoveryRun: 3, RecoveryThreshold: 3, RecoveryFirstOK: &first}
	down := MonitorTransition{MonitorID: "m1", Prev: StatusUp, Cur: StatusDown, Seq: 3}
	burn := SLOBurnAlert{MonitorID: "m1", Window: "1h", WindowSeconds: 3600, Objective: 99.9, BurnRate: 14.4,
		Threshold: 14.4, Firing: true}
	service := ServiceAlert{ServiceID: "s1", Firing: true, Signal: ServiceAlertSignal("health"), ServiceName: "checkout", Recipients: []string{"c1"}}
	step := EscalationStepAlert{IncidentID: "i1", MonitorID: "m1", MonitorName: "payments-api", Step: 1,
		ChannelIDs: []string{"c1"}}
	raw := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, c := range []struct {
		name, topic string
		payload     []byte
		monitor     string
		want        *EventMessage
	}{
		{"monitor DOWN", TopicMonitorTransition, raw(down), "m1", TransitionEventMessage(down, m)},
		{"monitor recovery with its snapshot", TopicMonitorTransition, raw(transition), "m1", TransitionEventMessage(transition, m)},
		{"burn alert", TopicSLOBurnAlert, raw(burn), "m1", BurnEventMessage(burn, m)},
		{"service alert", TopicServiceAlert, raw(service), "", ServiceAlertEventMessage(service)},
		{"escalation step", TopicEscalationStep, raw(step), "", EscalationStepEventMessage(step)},
	} {
		t.Run(c.name, func(t *testing.T) {
			id, err := OutboxEventMonitorID(c.topic, c.payload)
			if err != nil || id != c.monitor {
				t.Fatalf("OutboxEventMonitorID = %q, %v; want %q", id, err, c.monitor)
			}
			var mon *Monitor
			if id != "" {
				mon = &m
			}
			got, err := OutboxEventMessage(c.topic, c.payload, mon)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("OutboxEventMessage = %+v; want %+v", got, c.want)
			}
			if id != "" {
				if _, err := OutboxEventMessage(c.topic, c.payload, nil); !errors.Is(err, ErrNoEventMessage) {
					t.Fatalf("without its monitor: %v; want ErrNoEventMessage", err)
				}
			}
		})
	}
	// The functions are the outbox's expressions, not a copy of them.
	if got := TransitionEventMessage(down, m); got.Form != EventMessageTransition || got.Up || got.Monitor.ID != m.ID || got.Recovery != nil {
		t.Fatalf("DOWN message %+v", got)
	}
	if got := BurnEventMessage(burn, m); got.Form != EventMessageMonitorAlert || got.Text != burn.Message(m.Name) {
		t.Fatalf("burn message %+v", got)
	}
	if got := EscalationStepEventMessage(step); got.Form != EventMessageAlert || got.Text != step.Message() {
		t.Fatalf("step message %+v", got)
	}
	if got := ServiceAlertEventMessage(service); got.Form != EventMessageAlert || got.Text != service.Message() {
		t.Fatalf("service message %+v", got)
	}
	for _, topic := range []string{TopicSLAReport, TopicRegionWorkerAlert, TopicSubscriberConfirm, "incident_event"} {
		if _, err := OutboxEventMessage(topic, []byte(`{}`), &m); !errors.Is(err, ErrNoEventMessage) {
			t.Fatalf("%s: %v; want ErrNoEventMessage", topic, err)
		}
	}
	if _, err := OutboxEventMessage(TopicEscalationStep, []byte(`{"step": "x"}`), nil); err == nil {
		t.Fatal("a payload that does not decode rendered")
	}
}
