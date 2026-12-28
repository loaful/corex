-- What Client.Notify (notice.go) must know of the block rex.args.block before
-- it writes a notice to its terminal, asked in one rex process attached to the
-- block's session (rex do -s): the block (list_blocks), the session's clients,
-- the block's programs, and this server's host.
local function call(method, args)
  local v, err = rex.call(method, args)
  if err ~= nil then error(err, 0) end
  return v
end

local id, session = rex.args.block, rex.session_id
local out = { host = call("server.status").host_id }
for _, b in ipairs(call("session.list_blocks", { session_id = session }).blocks) do
  if b.block_id == id then out.block = b end
end
out.clients = call("session.list_clients", { session_id = session }).clients
out.process = call("block.method", { session_id = session, block_id = id, method = "process" })
return out
