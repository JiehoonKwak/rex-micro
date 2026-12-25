-- rex-micro: long-lived action worker that keeps one connection to this Mac's
-- Rex server (and reuses Rex's cached handles to remote hosts via
-- rex.server(host)), reading one JSON command per line from stdin and writing
-- one JSON reply per line to stdout. rex-micro prepends shared.lua and runs
-- this with `rex do -e`.

local attached = {}

local function get_server(host)
  if not host or host == "" then return rex, nil end
  local ok, srv = pcall(rex.server, host)
  if not ok or not srv then
    return nil, tostring(srv or ("could not reach host " .. host))
  end
  return srv, nil
end

local function ensure_attached(srv, host, session)
  if (session or "") == "" then return true, nil end
  local h = host or ""
  local by_host = attached[h]
  if by_host and by_host[session] then return true, nil end
  local _, serr = srv.call("session.attach", { session_id = session })
  if serr then return nil, serr end
  if not by_host then
    by_host = {}
    attached[h] = by_host
  end
  by_host[session] = true
  return true, nil
end

local function is_not_attached(err)
  return type(err) == "string" and err:find("not attached", 1, true) ~= nil
end

-- with_session attaches once per (host, session) before calling fn(). If the
-- server later detached our stream (409 stream is not attached to session),
-- clear the cached attachment, re-attach once, and retry fn().
local function with_session(srv, host, session, fn)
  local ok, aerr = ensure_attached(srv, host, session)
  if not ok then return nil, aerr end
  local res, err = fn()
  if err and is_not_attached(err) and (session or "") ~= "" then
    local by_host = attached[host or ""]
    if by_host then by_host[session] = nil end
    ok, aerr = ensure_attached(srv, host, session)
    if not ok then return nil, aerr end
    res, err = fn()
  end
  return res, err
end

local function do_show(req)
  local host = req.host or ""
  local srv, pref, err = rex, req.app or "", nil
  if host ~= "" then
    local _, label, aerr = app_client(rex, req.app or "")
    if aerr then return nil, aerr end
    if (label or "") == "" then
      return nil, "this Mac's Rex app has no label to find it on " .. host .. " by"
    end
    srv, err = get_server(host)
    if err then return nil, err end
    pref = label
  end
  local app, _, aerr = app_client(srv, pref)
  if aerr then return nil, aerr end
  local _, serr = with_session(srv, host, req.session, function()
    local _, err1 = srv.call("session.focus_block", { session_id = req.session, block_id = req.block })
    if err1 then return nil, err1 end
    if req.zoom then
      local _, err2 = srv.call("session.zoom_block", { session_id = req.session, block_id = req.block, zoom = true })
      if err2 then return nil, err2 end
    end
    return true, nil
  end)
  if serr then return nil, serr end
  _, serr = srv.call("client.perform", {
    client_id = app,
    action = "session.select",
    args = { session_id = req.session, window_id = req.window },
  })
  if serr then return nil, serr end
  return true, nil
end

local function do_zoom(req)
  local host = req.host or ""
  local srv, err = get_server(host)
  if err then return nil, err end
  local _, serr = with_session(srv, host, req.session, function()
    return srv.call("session.zoom_block", { session_id = req.session, block_id = req.block, zoom = req.zoom })
  end)
  if serr then return nil, serr end
  return true, nil
end

local function do_send_keys(req)
  local keys = req.keys or {}
  if (req.block or "") == "" then
    for _, k in ipairs(keys) do
      local _, serr = rex.call("client.perform", {
        client_id = req.app_id,
        action = "pane.send_key",
        args = { key = k },
      })
      if serr then return nil, serr end
    end
    return true, nil
  end
  local host = req.host or ""
  local srv, err = get_server(host)
  if err then return nil, err end
  local parts = {}
  for _, k in ipairs(keys) do parts[#parts + 1] = { key = k } end
  local _, serr = with_session(srv, host, req.session, function()
    return srv.block.call("com.superlogical.terminal", "input", {
      session_id = req.session,
      block_id = req.block,
      parts = parts,
    })
  end)
  if serr then return nil, serr end
  return true, nil
end

local function do_send_text(req)
  local host = req.host or ""
  local srv, err = get_server(host)
  if err then return nil, err end
  local text = req.text or ""
  local _, serr = with_session(srv, host, req.session, function()
    if req.submit then
      local trimmed = text:gsub("\n$", "")
      return srv.block.call("com.superlogical.terminal", "input", {
        session_id = req.session,
        block_id = req.block,
        parts = { { paste = trimmed }, { key = "enter" } },
      })
    end
    return srv.block.call("com.superlogical.terminal", "write", {
      session_id = req.session,
      block_id = req.block,
      data = text,
    })
  end)
  if serr then return nil, serr end
  return true, nil
end

local function do_perform(req)
  local _, serr = rex.call("client.perform", {
    client_id = req.app_id,
    action = req.action,
    args = req.args or {},
  })
  if serr then return nil, serr end
  return true, nil
end

local function do_clients(req)
  local host = req.host or ""
  local srv, err = get_server(host)
  if err then return nil, err end
  local list, cerr = srv.call("client.list", {})
  if cerr then return nil, cerr end
  return list, nil
end

local function dispatch(req)
  local op = req.op
  if op == "show" then
    return do_show(req)
  elseif op == "zoom" then
    return do_zoom(req)
  elseif op == "send_keys" then
    return do_send_keys(req)
  elseif op == "send_text" then
    return do_send_text(req)
  elseif op == "perform" then
    return do_perform(req)
  elseif op == "clients" then
    return do_clients(req)
  end
  return nil, "unknown worker op: " .. tostring(op)
end

while true do
  local line = io.stdin:read("*l")
  if not line then break end
  local ok, req = pcall(rex.json.decode, line)
  if not ok or type(req) ~= "table" then
    io.stdout:write(rex.json.encode({ ok = false, err = "invalid worker request" }), "\n")
    io.stdout:flush()
  else
    local call_ok, res, err = pcall(dispatch, req)
    local reply
    if not call_ok then
      reply = { ok = false, err = tostring(res) }
    elseif err ~= nil then
      reply = { ok = false, err = tostring(err) }
    elseif type(res) == "table" then
      reply = { ok = true, result = res }
    else
      reply = { ok = true }
    end
    io.stdout:write(rex.json.encode(reply), "\n")
    io.stdout:flush()
  end
end
