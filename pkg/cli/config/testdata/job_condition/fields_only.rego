package job

default run := false

# Reads the case and the run record only: neither the channel nor the
# new message count needs to be built for it.
run if {
	input.case.fields.product == "web"
	input.job.seconds_since_last_run == -1
}
