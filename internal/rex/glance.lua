-- One look at a session, for Client.Glance (glance.go). It runs attached to
-- the session (rex do -s) and returns the session's layout and, for each
-- block of rex.args.blocks, the block methods of rex.args.reads.
--
-- A read ends in v, its result; refused, the server's answer that it cannot
-- (a block closed, moved to another session, or a screen past the response
-- limit); or silent, no answer in --timeout. A silent block is asked nothing
-- more: its other reads would each wait as long.
local function call(method, args)
  local v, err = rex.call(method, args)
  if err == nil then return { v = v } end
  if err:find("code=", 1, true) then return { refused = err } end
  -- No answer. One block's own silence leaves the server answering; a server
  -- that is gone or stalled ends the script as one that was never reached.
  if rex.call("server.version") == nil then
    io.stderr:write("the server stopped answering: ", err, "\n")
    rex.stop(4)
  end
  return { silent = err }
end

local out = { panes = {} }
local layout = call("session.list_blocks", { session_id = rex.session_id })
if layout.v == nil then error(layout.refused or layout.silent, 0) end
out.blocks = layout.v.blocks
out.view = call("session.view", { session_id = rex.session_id }).v
if rex.args.server then out.server = call("server.status").v end

for i, id in ipairs(rex.args.blocks) do
  local pane, silent = {}, nil
  for _, method in ipairs(rex.args.reads) do
    local args = nil
    if method == "format" then args = { format = "vt" } end
    local r = silent or call("block.method",
      { session_id = rex.session_id, block_id = id, method = method, args = args })
    if r.silent then silent = r end
    pane[method] = r
  end
  out.panes[i] = { id = id, reads = pane }
end
return out
