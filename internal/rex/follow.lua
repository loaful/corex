-- What Client.FollowStatus (follow.go) reads: a line "<block> <state> <time>"
-- for each program status reported in the session, as it is reported, and an
-- empty one every rex.args.beat seconds. The empty one ends this process once
-- nobody reads it: a caller that was killed stops nothing itself.
local function say(line)
  io.stdout:write(line, "\n")
  io.stdout:flush()
end

rex.on("terminal.program_status_changed", function(ctx, ev)
  -- The record without an id is the program's own; others are parts of it.
  if ev.id == nil or ev.id == "" then
    say(ctx.block_id .. " " .. ev.record.state .. " " .. ev.record.updated_at)
  end
end)
rex.every(rex.args.beat, function() say("") end)
