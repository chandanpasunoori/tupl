-- ARGV[1]: {ifs, pre, post, now, ups = {{op, k, x, c}}}; op 0 touch, 1
-- create, 2 delete; x the expiration and now the write's moment, in
-- microseconds as strings ('0' for none), so that cjson keeps every digit;
-- c the caveat, as versions store it ('' for none).
-- ARGV[2]: the test clock in ms, or ''.
-- Every check runs before the first change: a script can't roll back.
local req = cjson.decode(ARGV[1])
local now = tonumber(req.now)
local h = head()
if req.ifs ~= 0 then
  local cur = schemaAt(h)
  if cur ~= req.ifs then return {'schema', tostring(cur)} end
end
local failed = checkConditions(req.pre, '0', nil, now)
if failed then return failed end
-- An expired version still stored is absent: Create and Touch replace it,
-- and Delete removes it.
local created, deleted, gone, newX, oldX, newC, oldC = {}, {}, {}, {}, {}, {}, {}
for _, u in ipairs(req.ups) do
  local vs = versions(u.k)
  local stored = isLive(vs)
  local x = stored and vs[#vs][3] or '0'
  local c = stored and vs[#vs][4] or ''
  local exists = stored and not expired(x, now)
  if u.op == 1 and exists then return {'exists', u.k} end
  if u.op == 2 or not (exists and x == u.x and c == u.c) then
    if stored then
      deleted[#deleted + 1] = u.k
      gone[u.k] = true
      oldX[u.k], oldC[u.k] = x, c
    end
    if u.op ~= 2 then
      created[#created + 1] = u.k
      newX[u.k], newC[u.k] = u.x, u.c
    end
  end
end
failed = checkConditions(req.post, '1', {created = created, deleted = gone}, now)
if failed then return failed end
if #created == 0 and #deleted == 0 then return {'ok', tostring(h)} end
local rev = h + 1
-- Deletes first: a key replaced in this revision closes its old version
-- before the new one opens.
for _, k in ipairs(deleted) do
  local vs = versions(k)
  vs[#vs][2] = rev
  setVersions(k, vs)
  redis.call('ZADD', P .. 'dead', rev, k)
  redis.call('ZREM', P .. 'x', k)
end
for _, k in ipairs(created) do
  local vs = versions(k)
  vs[#vs + 1] = {rev, 0, newX[k], newC[k]}
  setVersions(k, vs)
  index(k)
  if newX[k] ~= '0' then redis.call('ZADD', P .. 'x', newX[k], k) end
end
table.sort(created)
table.sort(deleted)
for i, k in ipairs(created) do created[i] = entry(k, newX[k], newC[k]) end
for i, k in ipairs(deleted) do deleted[i] = entry(k, oldX[k], oldC[k]) end
commit(rev, created, deleted, nil, ARGV[2])
return {'ok', tostring(rev)}
