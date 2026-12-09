# The settings parser of the recipes that pullgate ships (README
# "Recipes that pullgate ships"). It reads the settings file as data:
# one level of "key = value", with strings, booleans, whole numbers, and
# lists of strings on one line, and comments. Nothing is run.
#
#   awk -f settings.awk -v want=KEY -v file=SETTINGS SCHEMA SETTINGS
#
# SCHEMA has one line per key: "key type default". type is string,
# program, bool, int, list or table. A default "-" is empty; a list default
# is comma separated. It prints the value of KEY (a list: one line for each
# item; a table: one JSON object). Any error prints what is wrong and how
# to fix it, and exits 2: an unknown key, a key twice, a bad type, a table
# that is not in the schema, a control character.
#
# A table ([NAME], with NAME of type table in the schema) comes after the
# keys of the top level, and holds keys of any name in lower case, with a
# string, a boolean, a whole number or a list of strings. The program that
# reads the table checks its keys (the migrate recipe: the adapter's
# describe).

function fail(msg) {
	printf "%s line %d: %s. Fix: edit %s; the keys and their types are in the README of the recipe.\n", file, FNR, msg, file > "/dev/stderr"
	failed = 1
	exit 2
}

# str reads one quoted string at the start of s. It sets VAL to its text
# and REST to what follows. Basic strings ("...") may not hold a backslash;
# literal strings ('...') are taken as they are.
function str(s,    q, i) {
	q = substr(s, 1, 1)
	if (q != "\"" && q != "'")
		return 0
	i = index(substr(s, 2), q)
	if (i == 0)
		fail("a string has no end quote")
	VAL = substr(s, 2, i - 1)
	if (q == "\"" && index(VAL, "\\") > 0)
		fail("a backslash in a string; use a 'literal string' or no backslash")
	REST = substr(s, i + 2)
	return 1
}

# json quotes a string for JSON. Control characters are refused before.
function json(s,    out, i, c) {
	# A loop, not gsub: awks differ on backslashes in a replacement.
	out = ""
	for (i = 1; i <= length(s); i++) {
		c = substr(s, i, 1)
		if (c == "\\" || c == "\"")
			out = out "\\"
		out = out c
	}
	return "\"" out "\""
}

# tail checks that only spaces or a comment follow a value.
function tail(s) {
	sub(/^[ \t]+/, "", s)
	if (s != "" && substr(s, 1, 1) != "#")
		fail("text after the value")
}

FNR == NR {
	if ($0 ~ /^[ \t]*(#|$)/)
		next
	type[$1] = $2
	d = $0
	sub(/^[^ \t]+[ \t]+[^ \t]+[ \t]*/, "", d)
	if (d == "-")
		d = ""
	def[$1] = d
	next
}

{
	line = $0
	if (line ~ /[\001-\010\013-\037\177]/)
		fail("a control character")
	sub(/^[ \t]+/, "", line)
	if (line == "" || substr(line, 1, 1) == "#")
		next
	if (substr(line, 1, 1) == "[") {
		if (!match(line, /^\[[a-z0-9_]+\][ \t]*(#.*)?$/))
			fail("a [table] that is not [name] with a name in lower case")
		tab = substr(line, 2, index(line, "]") - 2)
		if (type[tab] != "table")
			fail("the table [" tab "]; the settings have one level only, besides the tables that the README names")
		if (tab in seen)
			fail("the table [" tab "] is there twice")
		seen[tab] = 1
		val[tab] = ""
		next
	}
	if (!match(line, /^[a-z0-9_]+[ \t]*=[ \t]*/))
		fail("not \"key = value\" with a key in lower case")
	k = line
	sub(/[ \t]*=.*/, "", k)
	v = substr(line, RLENGTH + 1)
	if (tab != "") {
		tk = tab SUBSEP k
		if (tk in seen)
			fail("the key \"" k "\" is set twice in [" tab "]")
		seen[tk] = 1
		c = substr(v, 1, 1)
		if (c == "\"" || c == "'") {
			str(v)
			tail(REST)
			j = json(VAL)
		} else if (match(v, /^(true|false)/)) {
			j = substr(v, 1, RLENGTH)
			tail(substr(v, RLENGTH + 1))
		} else if (match(v, /^[0-9]+/) && RLENGTH <= 9) {
			j = substr(v, 1, RLENGTH) + 0
			tail(substr(v, RLENGTH + 1))
		} else if (c == "[") {
			v = substr(v, 2)
			j = ""
			for (;;) {
				sub(/^[ \t]+/, "", v)
				if (substr(v, 1, 1) == "]") {
					v = substr(v, 2)
					break
				}
				if (!str(v))
					fail("\"" k "\" must be a list of strings on one line, like [\"a\", \"b\"]")
				j = j (j == "" ? "" : ", ") json(VAL)
				v = REST
				sub(/^[ \t]+/, "", v)
				if (substr(v, 1, 1) == ",")
					v = substr(v, 2)
				else if (substr(v, 1, 1) != "]")
					fail("\"" k "\" must be a list of strings on one line, like [\"a\", \"b\"]")
			}
			tail(v)
			j = "[" j "]"
		} else
			fail("\"" k "\" in [" tab "] must be a quoted string, true or false, a whole number, or a list of strings")
		val[tab] = val[tab] (val[tab] == "" ? "" : ", ") json(k) ": " j
		next
	}
	if (!(k in type))
		fail("unknown key \"" k "\"")
	if (k in seen)
		fail("the key \"" k "\" is set twice")
	seen[k] = 1
	t = type[k]
	if (t == "string" || t == "program") {
		if (!str(v))
			fail("\"" k "\" must be a quoted string")
		tail(REST)
		if (t == "program" && VAL !~ /^\//)
			fail("\"" k "\" must be an absolute path")
		val[k] = VAL
	} else if (t == "bool") {
		if (match(v, /^(true|false)/)) {
			val[k] = substr(v, 1, RLENGTH)
			tail(substr(v, RLENGTH + 1))
		} else
			fail("\"" k "\" must be true or false")
	} else if (t == "int") {
		if (match(v, /^[0-9]+/) && RLENGTH <= 9) {
			val[k] = substr(v, 1, RLENGTH) + 0
			tail(substr(v, RLENGTH + 1))
		} else
			fail("\"" k "\" must be a whole number")
	} else if (t == "list") {
		if (substr(v, 1, 1) != "[")
			fail("\"" k "\" must be a list of strings on one line, like [\"a\", \"b\"]")
		v = substr(v, 2)
		n = 0
		items = ""
		for (;;) {
			sub(/^[ \t]+/, "", v)
			if (substr(v, 1, 1) == "]") {
				v = substr(v, 2)
				break
			}
			if (!str(v))
				fail("\"" k "\" must be a list of strings on one line, like [\"a\", \"b\"]")
			if (VAL == "")
				fail("an empty string in the list \"" k "\"")
			items = items (n ? "\n" : "") VAL
			n++
			v = REST
			sub(/^[ \t]+/, "", v)
			if (substr(v, 1, 1) == ",")
				v = substr(v, 2)
			else if (substr(v, 1, 1) != "]")
				fail("\"" k "\" must be a list of strings on one line, like [\"a\", \"b\"]")
		}
		tail(v)
		val[k] = items
	} else if (t == "table")
		fail("\"" k "\" is a table: write it as [" k "], after the other keys")
	else
		fail("the schema has a bad type for \"" k "\"")
}

END {
	if (failed)
		exit 2
	if (!(want in type)) {
		printf "settings.awk: the recipe asks for the key \"%s\", which is not in its schema. Fix: report a bug in the recipe.\n", want > "/dev/stderr"
		exit 2
	}
	if (type[want] == "table")
		out = "{" val[want] "}"
	else if (want in val)
		out = val[want]
	else {
		out = def[want]
		if (type[want] == "list")
			gsub(/,/, "\n", out)
	}
	if (out != "")
		print out
}
