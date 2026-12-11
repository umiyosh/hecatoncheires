package job

default run := false

run if {
	input.case.new_message_count > 0
	input.case.seconds_since_created <= 72 * 3600
	not input.channel.archived
}
