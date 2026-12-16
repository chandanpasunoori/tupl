-- Shared by every script. KEYS[1] is the store's prefix, such as "{tupl}:";
-- the hash tag keeps every key of a store on one node.
--
-- v:<key>                 the versions of a relationship:
--                         "created,deleted[,expires[,caveat]];..." where
--                         deleted 0 means live, expires, in microseconds,
--                         is left out for none (or '0' before a caveat),
--                         and caveat is "name:context" in base64
-- x                       live keys that expire, by expiration (zset)
-- f:<type>:<id>#<rel>     relationship keys of one resource relation  (zset, lex)
-- r:<type>:<id>           relationship keys of one subject           (zset, lex)
-- t:<type>                relationship keys of one resource type     (zset, lex)
-- s:<type>                relationship keys of one subject type      (zset, lex)
-- all                     every relationship key                     (zset, lex)
-- dead                    keys with a deleted version, by revision   (zset)
-- head, oldest, id        the latest and oldest readable revisions, the store id
-- revs                    revisions, zero-padded, by commit time (ms) (zset)
-- schemas, schematext     schema revisions (zset) and their text (hash)
-- changes                 one stream entry per revision, id "<rev>-1"
local P = KEYS[1]

local function versions(key)
  local s = redis.call('GET', P .. 'v:' .. key)
  local out = {}
  if not s then return out end
  -- The expiration stays a string: Lua and cjson print numbers with 14
  -- significant digits, fewer than a microsecond time has.
  for c, d, x, k in string.gmatch(s, '(%d+),(%d+),?(%d*),?([%w+/=]*)') do
    if x == '' then x = '0' end
    out[#out + 1] = {tonumber(c), tonumber(d), x, k}
  end
  return out
end

local function setVersions(key, vs)
  if #vs == 0 then
    redis.call('DEL', P .. 'v:' .. key)
    return
  end
  local parts = {}
  for i, v in ipairs(vs) do
    parts[i] = string.format('%d,%d', v[1], v[2])
    local x, k = v[3] or '0', v[4] or ''
    if k ~= '' then
      parts[i] = parts[i] .. ',' .. x .. ',' .. k
    elseif x ~= '0' then
      parts[i] = parts[i] .. ',' .. x
    end
  end
  redis.call('SET', P .. 'v:' .. key, table.concat(parts, ';'))
end

-- visibleAt returns the version visible at revision r, or nil.
local function visibleAt(vs, r)
  for _, v in ipairs(vs) do
    if v[1] <= r and (v[2] == 0 or r < v[2]) then return v end
  end
  return nil
end

local function visible(vs, r) return visibleAt(vs, r) ~= nil end

-- expired reports whether expiration x, a string of microseconds or '0' for
-- none, has passed at now, a number of microseconds. Numbers this size are
-- exact in a double.
local function expired(x, now) return x ~= '0' and tonumber(x) <= now end

-- entry is a key as the scripts return it: with its expiration after a tab
-- when it has one, and its caveat after another when it has one.
local function entry(k, x, c)
  if c and c ~= '' then return k .. '\t' .. (x or '0') .. '\t' .. c end
  if x and x ~= '0' then return k .. '\t' .. x end
  return k
end

local function isLive(vs)
  local v = vs[#vs]
  return v ~= nil and v[2] == 0
end

-- parse splits a key at the first ':', '#', '@', ':' and '#', as the Go
-- parser does.
local function parse(key)
  local a = string.find(key, ':', 1, true)
  local b = string.find(key, '#', a + 1, true)
  local c = string.find(key, '@', b + 1, true)
  local d = string.find(key, ':', c + 1, true)
  local e = string.find(key, '#', d + 1, true)
  local si, sr
  if e then
    si, sr = string.sub(key, d + 1, e - 1), string.sub(key, e + 1)
  else
    si, sr = string.sub(key, d + 1), ''
  end
  return string.sub(key, 1, a - 1), string.sub(key, a + 1, b - 1), string.sub(key, b + 1, c - 1),
    string.sub(key, c + 1, d - 1), si, sr
end

-- A filter is {all, rt, ri, rl, s = {t, i, r, nw}}; a missing field matches
-- anything, and s.r = '' matches subjects without a relation.
local function matches(f, key)
  if f.all then return true end
  local rt, ri, rl, st, si, sr = parse(key)
  if f.rt and f.rt ~= rt then return false end
  if f.ri and f.ri ~= ri then return false end
  if f.rl and f.rl ~= rl then return false end
  local s = f.s
  if s then
    if s.t ~= st then return false end
    if s.i and s.i ~= si then return false end
    if s.r and s.r ~= sr then return false end
    if s.nw and si == '*' then return false end
  end
  return true
end

-- plan returns the zset and the key prefix to scan for a filter: always a
-- contiguous lex range, never a whole set filtered here.
local function plan(f)
  if f.all then return P .. 'all', '' end
  local s = f.s
  if f.rt and f.ri and f.rl then
    local pre = f.rt .. ':' .. f.ri .. '#' .. f.rl .. '@'
    if s then
      pre = pre .. s.t .. ':'
      if s.i then pre = pre .. s.i end
    end
    return P .. 'f:' .. f.rt .. ':' .. f.ri .. '#' .. f.rl, pre
  end
  if s and s.i then
    local pre = ''
    if f.rt then pre = f.rt .. ':' end
    return P .. 'r:' .. s.t .. ':' .. s.i, pre
  end
  if f.rt then
    local pre = f.rt .. ':'
    if f.ri then
      pre = pre .. f.ri .. '#'
      if f.rl then pre = pre .. f.rl .. '@' end
    end
    return P .. 't:' .. f.rt, pre
  end
  return P .. 's:' .. s.t, ''
end

-- scan calls fn(key) for each key of f's range after `after`, in key order,
-- until fn returns true or budget keys have been seen. It returns the last
-- key seen and whether the range ended.
local function scan(f, after, budget, fn)
  local zset, pre = plan(f)
  local lo = '[' .. pre
  if pre == '' then lo = '-' end
  if after ~= '' and after >= pre then lo = '(' .. after end
  local hi = '[' .. pre .. '\255'
  if pre == '' then hi = '+' end
  local last, seen = after, 0
  while true do
    local n = math.min(256, budget - seen)
    if n <= 0 then return last, false end
    local keys = redis.call('ZRANGEBYLEX', zset, lo, hi, 'LIMIT', 0, n)
    for _, k in ipairs(keys) do
      seen, last = seen + 1, k
      if fn(k) then return last, false end
    end
    if #keys < n then return last, true end
    lo = '(' .. last
  end
end

local function exactKey(f)
  local s = f.s
  if f.rt and f.ri and f.rl and s and s.i and s.r then
    local k = f.rt .. ':' .. f.ri .. '#' .. f.rl .. '@' .. s.t .. ':' .. s.i
    if s.r ~= '' then k = k .. '#' .. s.r end
    return k
  end
  return nil
end

-- anyLive reports whether a live relationship, unexpired at now, matches f,
-- after the overlay ov = {created = {keys}, deleted = {key = true}} when it
-- is given.
local function anyLive(f, ov, now)
  local function live(k)
    if ov and ov.deleted[k] then return false end
    local vs = versions(k)
    return isLive(vs) and not expired(vs[#vs][3], now) and matches(f, k)
  end
  local found = false
  local k = exactKey(f)
  if k then
    found = live(k)
  else
    scan(f, '', math.huge, function(key)
      found = live(key)
      return found
    end)
  end
  if not found and ov then
    for _, c in ipairs(ov.created) do
      if matches(f, c) then return true end
    end
  end
  return found
end

local function schemaAt(r)
  local s = redis.call('ZREVRANGEBYSCORE', P .. 'schemas', r, '-inf', 'LIMIT', 0, 1)
  if #s == 0 then return 0 end
  return tonumber(s[1])
end

local function index(k)
  local rt, ri, rl, st, si = parse(k)
  redis.call('ZADD', P .. 'f:' .. rt .. ':' .. ri .. '#' .. rl, 0, k)
  redis.call('ZADD', P .. 'r:' .. st .. ':' .. si, 0, k)
  redis.call('ZADD', P .. 't:' .. rt, 0, k)
  redis.call('ZADD', P .. 's:' .. st, 0, k)
  redis.call('ZADD', P .. 'all', 0, k)
end

local function unindex(k)
  local rt, ri, rl, st, si = parse(k)
  redis.call('ZREM', P .. 'f:' .. rt .. ':' .. ri .. '#' .. rl, k)
  redis.call('ZREM', P .. 'r:' .. st .. ':' .. si, k)
  redis.call('ZREM', P .. 't:' .. rt, k)
  redis.call('ZREM', P .. 's:' .. st, k)
  redis.call('ZREM', P .. 'all', k)
end

local function head() return tonumber(redis.call('GET', P .. 'head') or '0') end
local function oldest() return tonumber(redis.call('GET', P .. 'oldest') or '0') end

-- now is the server's clock in ms, or the test clock passed in.
local function now(test)
  if test and test ~= '' then return tonumber(test) end
  local t = redis.call('TIME')
  return tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end

-- commit records revision rev: the head, its commit time and its change.
local function commit(rev, created, deleted, schema, testNow)
  redis.call('SET', P .. 'head', rev)
  -- Zero-padded, so revisions committed in the same millisecond sort by
  -- number: compaction takes the last member below its horizon.
  redis.call('ZADD', P .. 'revs', now(testNow), string.format('%020d', rev))
  local fields = {'c', table.concat(created, '\n'), 'd', table.concat(deleted, '\n')}
  if schema then
    fields[#fields + 1] = 's'
    fields[#fields + 1] = schema
  end
  redis.call('XADD', P .. 'changes', string.format('%d-1', rev), unpack(fields))
end

local function checkConditions(list, post, ov, now)
  for i, c in ipairs(list or {}) do
    if anyLive(c.f, ov, now) ~= (c.m == 1) then
      return {'condition', tostring(i - 1), post}
    end
  end
  return nil
end
