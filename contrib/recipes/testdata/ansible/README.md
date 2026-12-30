# Test data of the ansible recipe

`tree/` is an Ansible repo with a secret (each one holds `S3CRET`) in every
place where Ansible can print one: a diff, a message, the output and the
arguments of a command, the item of a loop, the name of a play and of a
task, a name of two lines, an ignored and a rescued failure, a `no_log`
task.

`site.txt`, `nolog.txt` and `loopfail.txt` are the real output of
ansible-core 2.21.7 for `ansible-playbook --diff -i inventory.ini -c local`
with the playbook of that name (only the folders are changed).
`two-colour.txt` is the same for `first.yml second.yml`, with
`ANSIBLE_FORCE_COLOR=1`: one play recap after each playbook. The tests
give them to `apply` through a fake `ansible-playbook`. With a real
`ansible-playbook` on the host, a test runs `tree/` too.
