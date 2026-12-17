-- Forwards complete CRI messages from approved CSI containers. Only credential values
-- are replaced: names, paths, IP addresses and resource IDs are operational
-- context that Microsoft data classification permits in service logs, while
-- Geneva does not scrub what DGrep returns. Add a fixture to
-- hack/verify-geneva-sources.py with any new credential format.
local REDACTED = "[REDACTED]"
local MAX_MESSAGE = 16384
local KEY_MAX_LINES, KEY_MAX_GAP = 200, 10
local levels = { F = 1, E = 2, W = 3, I = 4 }
local loader = {
    ["LNet module not loaded; deferring recovery to sidecar restart."] = 3,
    ["Cannot find any ethernet network interface"] = 2,
}

local function set(...)
    local t = {}
    for _, v in ipairs({...}) do t[v] = true end
    return t
end

-- Key names are compared in lower case without "_", "-" and ".".
local secret_exact = set("sig", "pwd", "sas")
local secret_words = {
    "password", "passwd", "passphrase", "secret", "token", "credential", "apikey", "accountkey",
    "accesskey", "sharedkey", "storagekey", "privatekey", "primarykey", "secondarykey", "masterkey",
    "signingkey", "subscriptionkey", "clientkey", "xmsencryptionkey", "clientassertion",
    "signature", "authorization", "cookie",
}
-- These describe a credential rather than hold it: secretName, tokenFile, ...
local descriptive = {
    "name", "names", "namespace", "file", "path", "dir", "ref", "type", "kind", "id", "ids",
    "length", "size", "ttl", "expiry", "expires", "expiration", "url", "uri", "endpoint",
    "source", "provider", "count", "version", "request", "requests", "class", "audience",
    "audiences", "method", "algorithm", "mode", "scope", "scopes", "error", "err", "reason",
    "status", "state", "format", "policy",
}
-- Names that always hold a credential, even after another word and ": ".
local spaced = set(
    "authorization", "proxyauthorization", "cookie", "setcookie", "password", "passwd", "pwd",
    "passphrase", "clientsecret", "clientassertion", "accountkey", "accesskey", "apikey", "xapikey",
    "xauthtoken", "accesstoken", "refreshtoken", "idtoken", "sastoken", "sharedaccesskey",
    "ocpapimsubscriptionkey")
-- An HTTP header value runs to the end of its line: "Cookie: a=1; auth=2".
local headers = set("authorization", "proxyauthorization", "cookie", "setcookie")
local closers = { [")"] = "%(", ["]"] = "%[", ["}"] = "{" }
local placeholders = set(
    "true", "false", "null", "nil", "none", "<nil>", "empty", "***stripped***", "<redacted>",
    "redacted", REDACTED:lower())
local schemes = set(
    "bearer", "basic", "digest", "negotiate", "ntlm", "pop", "token", "sharedkey", "sharedkeylite",
    "sharedaccesssignature")

local function secret_key(key)
    local k = key:lower():gsub("[_%.%-]", "")
    if secret_exact[k] then return k end
    for _, word in ipairs(descriptive) do
        if #k > #word and k:sub(-#word) == word then return end
    end
    for _, word in ipairs(secret_words) do
        if k:find(word, 1, true) then return k end
    end
end

local function placeholder(value)
    return value == "" or placeholders[value:lower()] or value:match("^&?{%s*}$")
        or value:match("^map%[%s*%]$") or value:match("^%[%s*%]$")
end

local function backslashes(text, i)
    local _, e = text:find("^\\*", i)
    return e and math.max(e - i + 1, 0) or 0
end

-- A quote opened after `level` backslashes closes after the same number; JSON
-- inside a quoted log value is escaped one level deeper than the value itself.
local function closes(count, level)
    return count >= level and (count - level) % (2 * level + 2) == 0
end

local function preceding_backslashes(text, i, floor)
    local count = 0
    while i - count - 1 >= floor and text:byte(i - count - 1) == 92 do count = count + 1 end
    return count
end

local function closing_quote(text, from, level, quote)
    local i = from
    while true do
        i = text:find(quote, i, true)
        if not i then return end
        if closes(preceding_backslashes(text, i, from), level) then return i - level end
        i = i + 1
    end
end

-- End of a balanced {...} or [...] value, ignoring brackets inside strings.
local function container_end(text, open)
    local depth, level, inside = 0, nil, false
    for i = open, #text do
        local c = text:byte(i)
        if c == 34 then
            local count = preceding_backslashes(text, i, open)
            level = level or count
            if closes(count, level) then inside = not inside end
        elseif not inside then
            if c == 123 or c == 91 then
                depth = depth + 1
            elseif c == 125 or c == 93 then
                depth = depth - 1
                if depth == 0 then return i end
            end
        end
    end
    return #text
end

-- Drops trailing brackets that the value did not open: "(password=abc)".
local function trim_closers(text, s, e)
    local value, excess = text:sub(s, e), {}
    while e >= s do
        local c = text:sub(e, e)
        local open = closers[c]
        if not open then break end
        if not excess[c] then
            local _, opened = value:gsub(open, "")
            local _, closed = value:gsub("%" .. c, "")
            excess[c] = closed - opened
        end
        if excess[c] <= 0 then break end
        excess[c], e = excess[c] - 1, e - 1
    end
    return e
end

-- Returns the first and last byte of the value at `v`, and where to resume.
-- An unterminated value extends to the end of the line.
local function value_span(text, v)
    local level = backslashes(text, v)
    local c = text:sub(v + level, v + level)
    if c == '"' or (c == "'" and level == 0) then
        local from = v + level + 1
        local close = closing_quote(text, from, level, c)
        if not close then return from, #text, #text + 1 end
        return from, close - 1, close
    end
    if level > 0 then return end
    local open = text:match("^&?{", v) or text:match("^map%[", v) or text:match("^%[", v)
    if open then
        local e = container_end(text, v + #open - 1)
        return v, e, e + 1
    end
    local s, e = text:find("^[^%s'\"<>\\]+", v)
    if not s then return end
    -- Only another key ends an unquoted value: "a=1,2;b=3", "sig=a&se=b".
    local cut = text:sub(s, e):find("[,;&][%a_][%w_%.%-]*=")
    if cut then e = s + cut - 2 end
    -- Go wraps errors as "<value>: <cause>"; keep that separator.
    if e > s and text:sub(e, e) == ":" then e = e - 1 end
    -- Keep a list separator and the brackets around a pair: "{Password:abc}".
    if e >= s and text:find("^[,;]", e) then e = e - 1 end
    e = trim_closers(text, s, e)
    if e < s then return end
    -- An authorization scheme names the credential that follows it.
    if schemes[text:sub(s, e):lower()] then
        local _, credential = text:find("^[ \t]+[^%s'\"\\]+", e + 1)
        e = credential or e
    end
    return s, e, e + 1
end

-- The value of a header runs to the end of the line or of its quoted argument:
-- "Cookie: a=1; auth=2", -H 'Authorization: Bearer abc'.
local function header_span(text, v)
    if text:find("^[\"']", v) then return value_span(text, v) end
    local stop, from = #text + 1, v
    while true do
        local i, _, c = text:find("([\r\n\\\"'])", from)
        if not i then break end
        if (c ~= '"' and c ~= "'") or i == #text or text:find("^[%s,)%]}]", i + 1) then
            stop = i
            break
        end
        from = i + 1
    end
    local e = stop - 1
    while e >= v and text:find("^[ \t]", e) do e = e - 1 end
    if e < v then return end
    return v, e, e + 1
end

-- Go wraps errors as "failed to get token: <cause>", so a value after ": "
-- needs a label: a credential name, an identifier such as client_secret or
-- storageAccountKey, or a word at the start of the line, after punctuation
-- such as "] " or "{", or after a list bullet. Azure SDK errors start with
-- credential types: "DefaultAzureCredential: ".
local function label(text, s, e, key)
    if spaced[key] then return true end
    local name = text:sub(s, e)
    if name:find("[_%.%-]") or name:find("^%l+%u") then return true end
    if key:find("credential", 1, true) then return false end
    local p = s - 1
    while p > 0 and text:find("^[ \t]", p) do p = p - 1 end
    if p == 0 then return true end
    local prev = text:sub(p, p)
    if prev:find("^[%[%]{(,;&|\"']") then return true end
    return (prev == "-" or prev == "*") and (p == 1 or text:find("^[ \t]", p - 1) ~= nil)
end

-- key=value, key: value, JSON and escaped-JSON "key":"value", Go %+v
-- Key:value, and "--key value" or "-key value" command lines.
local function pair_value(text, s, e, key)
    local j, quoted = e + 1, false
    local count = backslashes(text, j)
    local q = text:sub(j + count, j + count)
    if q == '"' or (q == "'" and count == 0) then quoted, j = true, j + count + 1 end
    local _, w1 = text:find("^[ \t]*", j)
    local sep, next2 = text:sub(w1 + 1, w1 + 1), text:sub(w1 + 2, w1 + 3)
    local next1 = next2:sub(1, 1)
    if sep == "=" then
        if next1 == "=" or next1 == "~" then return end
    elseif sep == ":" then
        if next2 == "//" or next1 == ":" or next1 == "=" then return end
    else
        local flag = text:sub(s - 2, s - 1) == "--"
            or (text:sub(s - 1, s - 1) == "-" and (s == 2 or text:find("^[%s\"']", s - 2) ~= nil))
        if quoted or w1 < j or not flag or sep == "" or sep == "-" then return end
        return value_span(text, w1 + 1)
    end
    local _, w2 = text:find("^[ \t]*", w1 + 2)
    if sep == ":" and not quoted and (w1 >= j or w2 >= w1 + 2) then
        if not label(text, s, e, key) then return end
        if headers[key] then return header_span(text, w2 + 1) end
    end
    return value_span(text, w2 + 1)
end

local function redact_pairs(text)
    local out, last, i = {}, 1, 1
    while true do
        local s, e = text:find("[%a_][%w_%.%-]*", i)
        if not s then break end
        i = e + 1
        local key = secret_key(text:sub(s, e))
        if key then
            local vs, ve, resume = pair_value(text, s, e, key)
            if vs and not placeholder(text:sub(vs, ve)) then
                out[#out + 1] = text:sub(last, vs - 1)
                out[#out + 1] = REDACTED
                last, i = ve + 1, resume
            end
        end
    end
    out[#out + 1] = text:sub(last)
    return table.concat(out)
end

local BEGIN_KEY = "%-%-%-%-%-BEGIN [%u%d ]*PRIVATE KEY%-%-%-%-%-"
local END_KEY = "%-%-%-%-%-END [%u%d ]*PRIVATE KEY%-%-%-%-%-"
local open_keys = {}

-- A private key printed over several lines keeps its CRI stream redacted until
-- the END line, for at most KEY_MAX_LINES lines without a KEY_MAX_GAP s pause.
local function redact_private_keys(stream, sec, text)
    local out, pos = {}, 1
    local open = open_keys[stream]
    if open and (sec - open.sec > KEY_MAX_GAP or open.left <= 0) then
        open_keys[stream], open = nil, nil
    end
    if open then
        local s = text:find(END_KEY)
        if not s then
            open.left, open.sec = open.left - 1, sec
            return REDACTED
        end
        open_keys[stream] = nil
        if s > 1 then out[1] = REDACTED end
        pos = s
    end
    while true do
        local _, e = text:find(BEGIN_KEY, pos)
        if not e then break end
        out[#out + 1] = text:sub(pos, e)
        local s = text:find(END_KEY, e + 1)
        if not s then
            if e < #text then out[#out + 1] = REDACTED end
            open_keys[stream] = { left = KEY_MAX_LINES, sec = sec }
            return table.concat(out)
        end
        if s > e + 1 then out[#out + 1] = REDACTED end
        pos = s
    end
    out[#out + 1] = text:sub(pos)
    return table.concat(out)
end

-- Patterns that start with a run such as "%a[%w]*" retry at every character
-- of the run, so a long log line would take quadratic time. These scanners
-- anchor at "://" or "eyJ" instead.
local function has_scheme(text, at)
    local i = at - 1
    while i > 0 and text:find("^[%w+.%-]", i) do
        if text:find("^%a", i) then return true end
        i = i - 1
    end
end

local function redact_url_passwords(text)
    return (text:gsub("()(://[^/%s:@]+:)([^/%s@]+)@", function(at, prefix, password)
        if has_scheme(text, at) and not placeholder(password) then return prefix .. REDACTED .. "@" end
    end))
end

-- A JWT header and payload are base64url JSON objects, so both start "eyJ".
local function redact_jwts(text)
    local out, last, pos = {}, 1, 1
    while true do
        local s = text:find("eyJ", pos, true)
        if not s then break end
        local _, run = text:find("^[%w_%-]+", s)
        local _, e = text:find("^%.eyJ[%w_%-]+%.[%w_%-]*", run + 1)
        if run > s + 2 and e then
            out[#out + 1] = text:sub(last, s - 1)
            out[#out + 1] = REDACTED
            last, pos = e + 1, e + 1
        else
            -- A later "eyJ" in the same run has the same, failing, suffix.
            pos = run + 1
        end
    end
    out[#out + 1] = text:sub(last)
    return table.concat(out)
end

local function redact_text(text)
    text = redact_url_passwords(redact_pairs(text))
    text = text:gsub("([Bb][Ee][Aa][Rr][Ee][Rr]%s+)([%w%-._~+/]+=*)", function(prefix, token)
        -- Leave prose such as "bearer token" readable.
        if #token >= 16 or not token:match("^%a+$") then return prefix .. REDACTED end
    end)
    return redact_jwts(text)
end

local function level_of(container, text)
    local severity = text:match("^([IWEF])%d%d%d%d %d%d:%d%d:%d%d%.%d%d%d%d%d%d +%d+ [%w_.-]+:%d+%] ")
    if severity then return levels[severity] end
    if container == "lustre-loader" then
        -- The loader prefixes its own messages with GNU date -u.
        local body = text:match("^%a%a%a %a%a%a +%d%d? %d%d:%d%d:%d%d [AP]M UTC %d%d%d%d (.+)$")
                  or text:match("^%a%a%a %a%a%a +%d%d? %d%d:%d%d:%d%d UTC %d%d%d%d (.+)$")
        if body and loader[body] then return loader[body] end
    end
    return levels.I
end

-- Keep a tab; show other control characters (such as ANSI colors) as \xNN.
local function printable(text)
    return (text:gsub("[%z\1-\8\10-\31\127]", function(c)
        return string.format("\\x%02X", c:byte())
    end))
end

local function bounded(text)
    if #text <= MAX_MESSAGE then return text end
    local cut = MAX_MESSAGE
    -- Do not split a UTF-8 sequence.
    while cut > 0 and text:byte(cut + 1) >= 0x80 and text:byte(cut + 1) < 0xC0 do cut = cut - 1 end
    return text:sub(1, cut) .. " [truncated]"
end

local function dns_name(value)
    return type(value) == "string" and #value <= 253 and value:match("^[a-z0-9][a-z0-9.%-]*$")
end

-- The CRI parser also emits unmatched lines, using read-time. Only accept its
-- parsed stream, fragment flag and RFC3339 time matching the Forward envelope.
local function cri_record(record, timestamp)
    if record.stream ~= "stdout" and record.stream ~= "stderr" then return false end
    local flag = record._p or record.logtag
    if flag ~= "F" and flag ~= "P" then return false end
    if record.logtag and record.logtag ~= flag then return false end
    if type(record.time) ~= "string" or type(timestamp) ~= "table" then return false end
    local wall, rest = record.time:match("^(%d%d%d%d%-%d%d%-%d%dT%d%d:%d%d:%d%d)(.*)$")
    if not wall then return false end
    local fraction, zone = rest:match("^%.(%d+)(.*)$")
    zone = zone or rest
    local offset = 0
    if zone ~= "Z" then
        local sign, hours, mins = zone:match("^([+-])(%d%d):(%d%d)$")
        if not sign or tonumber(hours) > 23 or tonumber(mins) > 59 then return false end
        offset = (tonumber(hours) * 3600 + tonumber(mins) * 60) * (sign == "-" and -1 or 1)
    end
    fraction = fraction or ""
    if #fraction > 9 then return false end
    local nsec = tonumber((fraction .. "000000000"):sub(1, 9))
    -- Fluent Bit can truncate a fractional-second round trip (e.g. 15 ns
    -- becomes 14). Accept that specific result, not an arbitrary 1 ns drift.
    return (timestamp.nsec == nsec or timestamp.nsec == math.floor(nsec / 1e9 * 1e9))
        and os.date("!%Y-%m-%dT%H:%M:%S", timestamp.sec + offset) == wall
end

-- Fluent Bit keeps the FIRST frame's flag and time but the LAST frame's
-- offset. A timeout also emits P, and a restart can leave a bare final F.
-- For joins and gaps, require the exact same-stream P*F sequence back to a
-- known boundary. Read only the selected tail file, never a path from the log.
local LOOKBACK, FRAME_SIZE = 64 * 1024, 32 * 1024
local function verified_end(tag, record, flag, text, pending)
    local name = tag:match("^kube%.var%.log%.containers%.([%w_.%-]+%.log)$")
    if not name or #text > LOOKBACK + FRAME_SIZE then return end
    local prefix = record.kubernetes_pod_name .. "_" .. record.kubernetes_namespace_name .. "_" .. record.ContainerName .. "-"
    if name:sub(1, #prefix) ~= prefix then return end
    local offset = record.cri_offset
    local start = math.max(0, offset - LOOKBACK)
    local file = io.open("/var/log/containers/" .. name, "rb")
    if not file then return end
    local bytes = file:seek("set", start) and file:read(offset - start + FRAME_SIZE)
    file:close()
    if not bytes then return end

    local final = offset - start + 1
    local known, first, parts = start == 0 and not pending, nil, {}
    -- A window starting mid-file may start in the middle of a frame.
    local pos = start == 0 and 1 or (bytes:find("\n", 1, true) or #bytes) + 1
    while pos <= final do
        local stop = bytes:find("\n", pos, true)
        if not stop then return end
        local time, stream, mark, body = bytes:sub(pos, stop - 1):match("^(%S+) (%a+) ([PF]) (.-)\r?$")
        if pos == final then
            if not known or stream ~= record.stream or mark ~= "F" or (first or time) ~= record.time
                or (first and "P" or "F") ~= flag then return end
            parts[#parts + 1] = body
            if table.concat(parts) == text then return start + stop end
            return
        elseif stream == record.stream then
            if mark == "F" then
                known, first, parts = true, nil, {}
            else
                first = first or time
                parts[#parts + 1] = body
            end
        elseif stream ~= "stdout" and stream ~= "stderr" then
            known = false
        end
        pos = stop + 1
    end
end

-- Both streams share a file offset. A gap can hide a P on either stream;
-- restoring the boundary for one does not establish it for the other.
local cursors, files = {}, 0
local function complete_message(tag, record, text, metadata)
    local offset, flag, stream = record.cri_offset, record._p or record.logtag, record.stream
    if type(offset) ~= "number" or offset < 0 then return false end
    local cursor = cursors[tag]
    if not cursor then
        if files >= 128 then cursors, files = {}, 0 end
        cursor = {pending = {}}
        cursors[tag], files = cursor, files + 1
    end
    if offset ~= cursor.offset then
        cursor.stdout, cursor.stderr = offset == 0, offset == 0
    end
    if record.multiline_truncated or metadata.multiline_truncated then
        cursor.offset = nil
    elseif flag == "F" and cursor[stream] and not cursor.pending[stream] then
        -- Contiguous full frames need no extra I/O: three spaces, flag and LF.
        cursor.offset = offset + #record.time + #stream + #text + 5
    else
        cursor.offset = verified_end(tag, record, flag, text, cursor.pending[stream])
    end
    cursor[stream] = cursor.offset ~= nil
    -- Rotation can reset the offset to zero while a timed-out P is still open.
    cursor.pending[stream] = flag == "P" and not cursor[stream]
    return cursor[stream]
end

function redact(tag, timestamp, _, metadata, record)
    local text = record.log
    if text == nil then text = record.message end
    local pod, host, container = record.kubernetes_pod_name, record.kubernetes_host, record.ContainerName
    if type(text) ~= "string" or (record.log ~= nil and record.message ~= nil) or type(container) ~= "string"
        or not cri_record(record, timestamp) or not dns_name(pod) or not dns_name(host)
        or not complete_message(tag, record, text, metadata) then
        return 2, timestamp, metadata, {rejected = true}
    end
    text = text:gsub("\r?\n$", "")
    local level = level_of(container, text)
    text = redact_private_keys(pod .. "/" .. container .. "/" .. record.stream, timestamp.sec, text)
    text = redact_text(text)
    return 2, timestamp, metadata, {
        GenevaRedaction = "applied", Message = bounded(printable(text)), Level = level,
        ContainerName = container, PodName = pod, NamespaceName = record.kubernetes_namespace_name,
        Node = host,
    }
end
