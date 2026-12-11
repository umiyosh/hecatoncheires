package job

# Two complete definitions that disagree: evaluation errors on every input.
run := true

run := false if {
	input.case.id > 0
}
