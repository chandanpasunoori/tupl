-- ARGV[1]: {f, limit, partial, dry, pre, post}; ARGV[2]: test clock or '';
-- ARGV[3]: the most one call may delete.
local req = cjson.decode(ARGV[1])
local most = tonumber(ARGV[3])
local h = head()
local failed = checkConditions(req.pre, '0', nil)
if failed then return failed end
local want = most
if req.limit > 0 and req.limit < most then want = req.limit end
local keys = {}
local k = exactKey(req.f)
if k then
  if isLive(versions(k)) then keys[1] = k end
else
  scan(req.f, '', math.huge, function(key)
    if matches(req.f, key) and isLive(versions(key)) then keys[#keys + 1] = key end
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
failed = checkConditions(req.post, '1', {created = {}, deleted = gone})
if failed then return failed end
local moreFlag = '0'
if more then moreFlag = '1' end
if req.dry or #keys == 0 then return {'ok', tostring(h), tostring(#keys), moreFlag} end
local rev = h + 1
for _, key in ipairs(keys) do
  local vs = versions(key)
  vs[#vs][2] = rev
  setVersions(key, vs)
  redis.call('ZADD', P .. 'dead', rev, key)
end
commit(rev, {}, keys, nil, ARGV[2])
return {'ok', tostring(rev), tostring(#keys), moreFlag}
