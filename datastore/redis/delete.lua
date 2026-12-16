-- ARGV[1]: {f, limit, partial, dry, pre, post, now}, now in microseconds as
-- a string; ARGV[2]: test clock or ''; ARGV[3]: the most one call may
-- delete. Relationships expired at now neither match nor count.
local req = cjson.decode(ARGV[1])
local most = tonumber(ARGV[3])
local now = tonumber(req.now)
local h = head()
local failed = checkConditions(req.pre, '0', nil, now)
if failed then return failed end
local function unexpired(key)
  local vs = versions(key)
  return isLive(vs) and not expired(vs[#vs][3], now)
end
local want = most
if req.limit > 0 and req.limit < most then want = req.limit end
local keys = {}
local k = exactKey(req.f)
if k then
  if unexpired(k) then keys[1] = k end
else
  scan(req.f, '', math.huge, function(key)
    if matches(req.f, key) and unexpired(key) then keys[#keys + 1] = key end
    return #keys > want
  end)
end
local more = false
if #keys > want then
  if not req.partial then
    if req.limit > 0 and req.limit <= most then return {'toomany', tostring(req.limit), '0'} end
    return {'toomany', tostring(most), '1'}
  end
  keys[#keys] = nil
  more = true
end
local gone = {}
for _, key in ipairs(keys) do gone[key] = true end
failed = checkConditions(req.post, '1', {created = {}, deleted = gone}, now)
if failed then return failed end
local moreFlag = '0'
if more then moreFlag = '1' end
if req.dry or #keys == 0 then return {'ok', tostring(h), tostring(#keys), moreFlag} end
local rev = h + 1
local entries = {}
for i, key in ipairs(keys) do
  local vs = versions(key)
  entries[i] = entry(key, vs[#vs][3], vs[#vs][4])
  vs[#vs][2] = rev
  setVersions(key, vs)
  redis.call('ZADD', P .. 'dead', rev, key)
  redis.call('ZREM', P .. 'x', key)
end
commit(rev, {}, entries, nil, ARGV[2])
return {'ok', tostring(rev), tostring(#keys), moreFlag}
