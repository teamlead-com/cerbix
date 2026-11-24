package metrics

// cerbix_phone_instance_quota_used{kind} (FR-041c §9): the instance's two quota counters this UTC
// month, read from the database by the scheduler leader and forgotten when it steps down — a standby
// exporting the previous leader's sample would make two scrapes disagree about one table (the
// retained-changes gauge's rule). Per-project usage is an API read-out, never a metric.

// SetPhoneInstanceQuotaUsed publishes the leader's sample of the instance's counters.
func (r *Registry) SetPhoneInstanceQuotaUsed(sms, minutes int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.phone.instanceQuota = &[2]int64{sms, minutes}
}

// ClearPhoneInstanceQuotaUsed forgets the gauge (scheduler leadership lost).
func (r *Registry) ClearPhoneInstanceQuotaUsed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.phone.instanceQuota = nil
}

func (p phoneMetrics) writeInstanceQuota(w *prometheusWriter) {
	if p.instanceQuota == nil {
		return
	}
	w.println("# HELP cerbix_phone_instance_quota_used The instance's phone quota counters this UTC month, by kind; exported by the scheduler leader.")
	w.println("# TYPE cerbix_phone_instance_quota_used gauge")
	w.printf("cerbix_phone_instance_quota_used{kind=%q} %d\n", "call_minutes", p.instanceQuota[1])
	w.printf("cerbix_phone_instance_quota_used{kind=%q} %d\n", "sms_segments", p.instanceQuota[0])
}
