-- Nothing captured from a log body becomes an output value. Add new events
-- here only with a source fixture and a reviewed, constant output message.
local levels = { F = 1, E = 2, W = 3, I = 4 }
local rpc = {}
for _, method in ipairs({
    "Identity/GetPluginInfo", "Identity/GetPluginCapabilities", "Identity/Probe",
    "Controller/ControllerGetCapabilities", "Controller/CreateVolume",
    "Controller/DeleteVolume", "Controller/ValidateVolumeCapabilities",
    "Node/NodeGetInfo", "Node/NodeGetCapabilities", "Node/NodeGetVolumeStats",
    "Node/NodeStageVolume", "Node/NodeUnstageVolume", "Node/NodePublishVolume",
    "Node/NodeUnpublishVolume",
}) do
    local event = "GRPC call: /csi.v1." .. method
    rpc[event] = event
end

local loader = {
    ["Enabling Lustre client kernel modules."] = {4, "Loading Lustre client modules"},
    ["Enabled Lustre client kernel modules."] = {4, "Lustre client modules loaded"},
    ["Lustre client kernel modules unloaded on teardown."] = {4, "Lustre client modules unloaded"},
    ["LNet module not loaded; deferring recovery to sidecar restart."] = {3, "LNet module unavailable"},
    ["Cannot find any ethernet network interface"] = {2, "No ethernet interface for LNet"},
}

local function classify(container, text, fragmented)
    if type(text) ~= "string" or #text > 8192 then return end
    text = text:gsub("\r?\n$", "")
    if text:find("%c") then return end
    if container == "lustre-loader" then
        if fragmented then return end
        -- The loader prefixes these exact echo messages with GNU date -u.
        local body = text:match("^%a%a%a %a%a%a +%d%d? %d%d:%d%d:%d%d [AP]M UTC %d%d%d%d (.+)$")
                  or text:match("^%a%a%a %a%a%a +%d%d? %d%d:%d%d:%d%d UTC %d%d%d%d (.+)$")
        local event = loader[body]
        if event then return event[1], event[2] end
        return
    end
    local severity, body = text:match("^([IWEF])%d%d%d%d %d%d:%d%d:%d%d%.%d%d%d%d%d%d +%d+ [%w_.-]+:%d+%] (.+)$")
    if not severity then return end
    -- CRI retains the *first* P flag even after a successful P/F join. Only
    -- accept a complete fixed RPC from this ambiguous form, never a prefix.
    if fragmented then
        if container == "azurelustre" and severity == "I" then return levels.I, rpc[body] end
        return
    end
    local message
    if container == "azurelustre" then
        if severity == "I" then message = rpc[body] end
        if severity == "E" and body:match('^GRPC error: rpc error: code = Internal desc = Could not mount ".+" at ".+": .+') then
            message = "CSI mount failed"
        elseif severity == "E" and body:match("^GRPC error: .+") then
            message = "CSI RPC failed"
        end
        if severity == "E" and body:match("^error when creating AMLFS .+") then message = "CSI provisioning failed" end
        if severity == "W" and body:match("^failed to unmount lustre server: .+") then message = "CSI unmount failed" end
    elseif container == "csi-provisioner" then
        if severity == "I" and body == "Building kube configs for running in cluster..." then
            message = "Provisioner initializing in-cluster configuration"
        elseif severity == "I" and body:match("^successfully acquired lease .+") then
            message = "Provisioner acquired leader lease"
        elseif severity == "F" and body:match("^Error getting CSI driver capabilities: .+") then
            message = "Provisioner could not get driver capabilities"
        end
    elseif container == "node-driver-registrar" then
        if severity == "I" and body:match('^"Registration Server started" socketPath=') then
            message = "CSI registration server started"
        end
    elseif container == "liveness-probe" then
        if severity == "I" and body == '"Calling CSI driver to discover driver name"' then
            message = "CSI liveness probe discovering driver"
        elseif severity == "E" and (body == '"Health check failed"' or body:match('^"Health check failed" err=')) then
            message = "CSI health check failed"
        end
    end
    return levels[severity], message
end

local function dns_name(value)
    return type(value) == "string" and #value <= 253 and value:match("^[a-z0-9][a-z0-9.%-]*$")
end

-- The CRI parser also emits unmatched lines, using read-time. Only accept its
-- parsed stream, fragment flag and RFC3339 time matching the Forward envelope.
local function cri_record(record, timestamp)
    if record.stream ~= "stdout" and record.stream ~= "stderr" then return false end
    local flag = record._p or record.logtag
    if (flag ~= "F" and flag ~= "P") or record.multiline_truncated then return false end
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
    return #fraction <= 9 and tonumber((fraction .. "000000000"):sub(1, 9)) == timestamp.nsec
        and os.date("!%Y-%m-%dT%H:%M:%S", timestamp.sec + offset) == wall
end

function sanitize(_, timestamp, record)
    local level, message
    if cri_record(record, timestamp) and not (record.log ~= nil and record.message ~= nil)
        and dns_name(record.kubernetes_pod_name) and dns_name(record.kubernetes_host) then
        level, message = classify(record.ContainerName, record.log or record.message, record._p == "P" or record.logtag == "P")
    end
    if not message then return 2, timestamp, {rejected = true} end
    return 2, timestamp, {
        GenevaCatalog = "accepted", Message = message, Level = level, ContainerName = record.ContainerName,
        PodName = record.kubernetes_pod_name, NamespaceName = record.kubernetes_namespace_name,
        Node = record.kubernetes_host,
    }
end
