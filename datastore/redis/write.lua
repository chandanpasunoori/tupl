-- ARGV[1]: {ifs, pre, post, ups = {{op, k}}}; op 0 touch, 1 create, 2 delete.
-- ARGV[2]: the test clock in ms, or ''.
-- Every check runs before the first change: a script can't roll back.
local req = cjson.decode(ARGV[1])
local h = head()
if req.ifs ~= 0 then
  local cur = schemaAt(h)
  if cur ~= req.ifs then return {'schema', tostring(cur)} end
end
local failed = checkConditions(req.pre, '0', nil)
if failed then return failed end
local created, deleted, gone = {}, {}, {}
for _, u in ipairs(req.ups) do
  local live = isLive(versions(u.k))
  if u.op == 1 and live then return {'exists', u.k} end
  if u.op ~= 2 and not live then
    created[#created + 1] = u.k
  elseif u.op == 2 and live then
    deleted[#deleted + 1] = u.k
    gone[u.k] = true
  end
end
failed = checkConditions(req.post, '1', {created = created, deleted = gone})
if failed then return failed end
if #created == 0 and #deleted == 0 then return {'ok', tostring(h)} end
local rev = h + 1
for _, k in ipairs(created) do
  local vs = versions(k)
  vs[#vs + 1] = {rev, 0}
  setVersions(k, vs)
  index(k)
end
for _, k in ipairs(deleted) do
  local vs = versions(k)
  vs[#vs][2] = rev
  setVersions(k, vs)
  redis.call('ZADD', P .. 'dead', rev, k)
end
table.sort(created)
table.sort(deleted)
commit(rev, created, deleted, nil, ARGV[2])
return {'ok', tostring(rev)}
