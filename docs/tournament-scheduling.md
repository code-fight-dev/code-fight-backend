# Tournament deadlines

Schedule fields are RFC 3339 timestamps and are returned in UTC. A match's
submission cutoff is the earlier of its own expiry and the tournament's
`endsAt`. Backend admits submissions strictly before that cutoff and rejects
later submissions with HTTP 409.

An admitted submission can receive a verdict until 30 minutes after `endsAt`.
The tournament stays `running` while eligible executions or already received
match results are pending. At the end of the 30-minute window, the scheduler
marks submissions still waiting for Judge as failed with the `system_error`
verdict, `judge_result_timed_out_at`, and an explanatory `error_message`.
It records the timeout count in the tournament audit log. Late callbacks
cannot change those submissions.
Final standings and participation history include the eligible verdicts that
arrived in time.
