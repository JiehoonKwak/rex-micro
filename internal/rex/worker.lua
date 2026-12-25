-- rex-micro: long-lived action worker that keeps one connection to this Mac's
-- Rex server (and cached handles to remote hosts via rex.server(host)), reading
-- one JSON command per line from stdin and writing one JSON reply per line to
-- stdout. rex-micro prepends shared.lua and runs this with `rex do -e`.

local servers = {}

local function get_server(host)
  if not host or host == "" then return rex, nil end
  local cached = servers[host]
  if cached then return cached, nil end
  local ok, srv = pcall(rex.server, host)
  if not ok or not srv then
    return nil, tostring(srv or ("could not reach host " .. host))
  end
  servers[host] = srv
  return srv, nil
end

local function drop_server(host)
  if host and host ~= "" then servers[host] = nil end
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
  local _, serr = srv.call("session.attach", { session_id = req.session })
  if serr then return nil, serr end
  _, serr = srv.call("session.focus_block", { session_id = req.session, block_id = req.block })
  if serr then return nil, serr end
  if req.zoom then
    _, serr = srv.call("session.zoom_block", { session_id = req.session, block_id = req.block, zoom = true })
    if serr then return nil, serr end
  end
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
  local _, serr = srv.call("session.attach", { session_id = req.session })
  if serr then return nil, serr end
  _, serr = srv.call("session.zoom_block", { session_id = req.session, block_id = req.block, zoom = req.zoom })
  if serr then return nil, serr end
  return true, nil
end

local function do_send_keys(req)
  local keys = req.keys or {}
  if (req.block or "") == "" then
    local app = req.app_id or ""
    if app == "" then
      local found, _, aerr = app_client(rex, req.app or "")
      if aerr then return nil, aerr end
      app = found
    end
    for _, k in ipairs(keys) do
      local _, serr = rex.call("client.perform", {
        client_id = app,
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
  local _, serr = srv.block.call("com.superlogical.terminal", "input", {
    session_id = req.session,
    block_id = req.block,
    parts = parts,
  })
  if serr then return nil, serr end
  return true, nil
end

local function do_send_text(req)
  local host = req.host or ""
  local srv, err = get_server(host)
  if err then return nil, err end
  local text = req.text or ""
  if req.submit then
    text = text:gsub("\n$", "")
    local _, serr = srv.block.call("com.superlogical.terminal", "input", {
      session_id = req.session,
      block_id = req.block,
      parts = { { paste = text }, { key = "enter" } },
    })
    if serr then return nil, serr end
    return true, nil
  end
  local _, serr = srv.block.call("com.superlogical.terminal", "write", {
    session_id = req.session,
    block_id = req.block,
    data = text,
  })
  if serr then return nil, serr end
  return true, nil
end

local function do_perform(req)
  local app = req.app_id or ""
  if app == "" then
    local found, _, aerr = app_client(rex, req.app or "")
    if aerr then return nil, aerr end
    app = found
  end
  local _, serr = rex.call("client.perform", {
    client_id = app,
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
  local host = req.host or ""
  if op == "show" then
    local ok, err = do_show(req)
    if not ok and host ~= "" then
      -- A cached remote server handle can go stale after the host restarts;
      -- reconnect once before reporting the failure.
      drop_server(host)
      ok, err = do_show(req)
    end
    return ok, err
  elseif op == "zoom" then
    local ok, err = do_zoom(req)
    if not ok and host ~= "" then
      drop_server(host)
      ok, err = do_zoom(req)
    end
    return ok, err
  elseif op == "send_keys" then
    local ok, err = do_send_keys(req)
    if not ok and host ~= "" then drop_server(host) end
    return ok, err
  elseif op == "send_text" then
    local ok, err = do_send_text(req)
    if not ok and host ~= "" then drop_server(host) end
    return ok, err
  elseif op == "perform" then
    return do_perform(req)
  elseif op == "clients" then
    local res, err = do_clients(req)
    if not res and host ~= "" then
      drop_server(host)
      res, err = do_clients(req)
    end
    return res, err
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
