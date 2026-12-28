#!/usr/bin/env bash
# Read the effective config and report logging settings for each server block.
set -euo pipefail
scan() {
    LC_ALL=C awk '
    function emit(    token) {
        if (!have) return
        token = value
        if (literal && token ~ /^[{};]$/) token = "\\" token
        push(token)
        value = ""
        have = literal = 0
    }
    # Record include directives as they are lexed, before looking for
    # section headers. Comment-shaped markers outside that set stay comments.
    function push(token,    pattern) {
        tokens[file, ++size[file]] = token
        if (token ~ /^[{};]$/) {
            if (token == ";" && head == "include" && argc == 1) {
                pattern = absolute(first_arg)
                if (pattern !~ /\[/) reached[pattern] = 1
            }
            head = ""
            argc = 0
        } else if (head == "") head = token
        else if (++argc == 1) first_arg = token
    }
    function lex(text,    i, c, nextchar) {
        for (i = 1; i <= length(text); i++) {
            c = substr(text, i, 1)
            if (c == "\\") {
                nextchar = substr(text, ++i, 1)
                value = value nextchar
                have = literal = 1
            } else if (quote) {
                if (c == quote) quote = ""
                else value = value c
            } else if (c == "\"" || c == "\047") {
                quote = c
                have = literal = 1
            } else if (c == "#" && !have) {
                break
            } else if (c ~ /[[:space:]]/) {
                emit()
            } else if (c == "{" && value ~ /\$$/) {
                variable = 1
                value = value c
            } else if (c == "}" && variable) {
                variable = 0
                value = value c
            } else if (c ~ /^[{};]$/) {
                emit()
                push(c)
            } else {
                value = value c
                have = 1
            }
        }
        if (quote) value = value "\n"
        else emit()
    }
    function block(    i, name) {
        if (!depth) return "main"
        name = names[1]
        for (i = 2; i <= depth; i++) name = name "/" names[i]
        return name
    }
    function issue(reason) {
        if (server) {
            reasons = reasons (reasons == "" ? "" : "; ") block() ": " reason
        } else {
            printf "%s FAIL %s\n", block(), reason
            failed = 1
        }
    }
    function unsafe_format(arg) {
        return tolower(arg) ~ /\$(\{(request|request_uri|args|query_string|arg_[A-Za-z0-9_]+)\}|(request|request_uri|args|query_string|arg_[A-Za-z0-9_]+)([^A-Za-z0-9_]|$))/
    }
    function absolute(path,    result, terms, count, i) {
        if (path !~ /^\//) path = prefix path
        count = split(path, terms, "/")
        for (i = 1; i <= count; i++) {
            if (terms[i] == "" || terms[i] == ".") continue
            if (terms[i] == "..") sub(/\/[^\/]*$/, "", result)
            else result = result "/" terms[i]
        }
        return result
    }
    function glob(pattern,    result, i, c) {
        result = "^"
        for (i = 1; i <= length(pattern); i++) {
            c = substr(pattern, i, 1)
            if (c == "*") result = result "[^/]*"
            else if (c == "?") result = result "[^/]"
            else {
                if (index(".+^$(){}|\\[]", c)) result = result "\\"
                result = result c
            }
        }
        return result "$"
    }
    function reached_by_include(path,    pattern) {
        for (pattern in reached) {
            if (path ~ glob(pattern)) return 1
        }
        return 0
    }
    function include(path,    target, pattern, i) {
        target = absolute(path)
        if (target ~ /\[/) {
            issue("include " path " uses an unsupported bracket glob")
            return
        }
        if (target !~ /[*?]/) {
            if (target in files) scan_file(files[target])
            else issue("include " path " is missing from the dump")
            return
        }
        pattern = glob(target)
        for (i = 1; i <= file; i++) {
            if (paths[i] ~ pattern) scan_file(i)
        }
    }
    function scan_file(id,    i, token, directive, arg, n, starting_depth, k) {
        if (active[id]) {
            issue("recursive include " paths[id])
            return
        }
        active[id] = 1
        starting_depth = depth
        for (i = 1; i <= size[id]; i++) {
            token = tokens[id, i]
            if (token == "{") {
                names[++depth] = directive
                for (k = 1; k <= n; k++) names[depth] = names[depth] " " arg[k]
                if (directive == "server" && !server) {
                    names[depth] = "server " ++blocks
                    server = depth
                    access = error = 0
                    reasons = ""
                }
            } else if (token == "}") {
                if (depth <= starting_depth) {
                    issue("unmatched closing brace in " paths[id])
                    break
                }
                if (server == depth) {
                    if (!access) issue("missing access_log off")
                    if (!error) issue("missing error_log at crit")
                    printf "server %d %s\n", blocks, reasons == "" ? "PASS" : "FAIL " reasons
                    if (reasons != "") failed = 1
                    server = 0
                }
                depth--
            } else if (token == ";") {
                if (directive == "include") {
                    if (n == 1) include(arg[1])
                    else issue("include requires one path")
                } else if (server && directive == "access_log") {
                    if (n != 1 || arg[1] != "off") issue("access_log enables request logging")
                    else if (depth == server) access = 1
                } else if (server && directive == "error_log") {
                    if (n != 2 || arg[2] != "crit") issue("error_log level is not crit")
                    else if (depth == server) error = 1
                } else if (directive == "log_format" && (depth == 0 || (depth == 1 && names[1] == "http"))) {
                    for (k = 2; k <= n; k++) {
                        if (unsafe_format(arg[k])) {
                            issue("log_format " arg[1] " uses a request variable")
                            break
                        }
                    }
                }
            } else {
                if (directive == "") directive = token
                else arg[++n] = token
                continue
            }
            directive = ""
            n = 0
        }
        if (depth != starting_depth || directive != "") issue("incomplete configuration in " paths[id])
        delete active[id]
    }
    BEGIN { file = 1 }
    /^# configuration file .*:$/ && !quote {
        path = substr($0, 22, length($0) - 22)
        if (!dump && !size[file]) {
            dump = 1
            prefix = path
            sub(/[^\/]*$/, "", prefix)
            paths[file] = absolute(path)
        } else {
            path = absolute(path)
            if (!reached_by_include(path) || path in files) next
            paths[++file] = path
            head = ""
            argc = 0
        }
        files[paths[file]] = file
        next
    }
    { lex($0) }
    END {
        scan_file(1)
        if (quote) issue("unterminated quoted argument in " paths[file])
        if (server) {
            printf "server %d FAIL %s\n", blocks, reasons
            failed = 1
        }
        if (!blocks && !failed) issue("no server blocks in the configuration")
        if (failed) exit 1
    }
    '
}
if [[ ${1:-} == --stdin ]]; then
    scan
else
    nginx -T | scan
fi
