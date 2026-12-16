-- ARGV[1]: before, in microseconds as a string; ARGV[2]: the most to delete;
-- ARGV[3]: the test clock in ms, or ''. Deletes, in one revision, up to that
-- many live keys expired by before, the earliest first. The x index only
-- suggests them: each one's own version decides, and an index entry that
-- doesn't match it is corrected and skipped. Returns the revision, how many
-- were deleted, and the earliest expiration left, '0' for none.
local before = tonumber(ARGV[1])
local cands = redis.call('ZRANGEBYSCORE', P .. 'x', '-inf', ARGV[1], 'LIMIT', 0, tonumber(ARGV[2]))
local keys, x, c = {}, {}, {}
for _, k in ipairs(cands) do
  local vs = versions(k)
  local live = isLive(vs) and vs[#vs][3] ~= '0'
  if live and expired(vs[#vs][3], before) then
    keys[#keys + 1] = k
    x[k], c[k] = vs[#vs][3], vs[#vs][4]
  elseif live then
    redis.call('ZADD', P .. 'x', vs[#vs][3], k)
  else
    redis.call('ZREM', P .. 'x', k)
  end
end
local h = head()
local rev = h
if #keys > 0 then
  rev = h + 1
  table.sort(keys)
  local entries = {}
  for i, k in ipairs(keys) do
    local vs = versions(k)
    vs[#vs][2] = rev
    setVersions(k, vs)
    redis.call('ZADD', P .. 'dead', rev, k)
    redis.call('ZREM', P .. 'x', k)
    entries[i] = entry(k, x[k], c[k])
  end
  commit(rev, {}, entries, nil, ARGV[3])
end
-- The earliest left, read from its version rather than its score.
local next = '0'
local first = redis.call('ZRANGE', P .. 'x', 0, 0)
if #first > 0 then
  local vs = versions(first[1])
  if isLive(vs) then next = vs[#vs][3] end
end
return {tostring(rev), tostring(#keys), next}
