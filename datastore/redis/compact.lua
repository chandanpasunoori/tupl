-- ARGV[1]: retention in ms, ARGV[2]: test clock or '', ARGV[3]: how many
-- deleted relationships to clean up in this call. Returns 1 if more remain.
-- The oldest readable revision moves before anything is deleted.
local horizon = now(ARGV[2]) - tonumber(ARGV[1])
local r = redis.call('ZRANGE', P .. 'revs', '(' .. horizon, '-inf', 'BYSCORE', 'REV', 'LIMIT', 0, 1)
local o = oldest()
if #r > 0 and tonumber(r[1]) > o then
  o = tonumber(r[1])
  redis.call('SET', P .. 'oldest', o)
  redis.call('ZREMRANGEBYSCORE', P .. 'revs', '-inf', '(' .. horizon)
  redis.call('XTRIM', P .. 'changes', 'MINID', string.format('%d-0', o + 1))
  local keep = schemaAt(o)
  local old = redis.call('ZRANGEBYSCORE', P .. 'schemas', '-inf', '(' .. keep)
  for _, s in ipairs(old) do redis.call('HDEL', P .. 'schematext', s) end
  redis.call('ZREMRANGEBYSCORE', P .. 'schemas', '-inf', '(' .. keep)
end
local batch = tonumber(ARGV[3])
local dead = redis.call('ZRANGEBYSCORE', P .. 'dead', '-inf', o, 'LIMIT', 0, batch)
for _, k in ipairs(dead) do
  local keep, latest = {}, 0
  for _, v in ipairs(versions(k)) do
    if v[2] == 0 or v[2] > o then
      keep[#keep + 1] = v
      if v[2] > latest then latest = v[2] end
    end
  end
  setVersions(k, keep)
  redis.call('ZREM', P .. 'dead', k)
  if #keep == 0 then
    unindex(k)
  elseif latest > 0 then
    redis.call('ZADD', P .. 'dead', latest, k)
  end
end
if #dead == batch then return 1 end
return 0
