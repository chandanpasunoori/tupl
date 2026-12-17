-- Several reads at once: ARGV[1] the filters and ARGV[2] the key each starts
-- after, both JSON arrays, ARGV[3] the revision, ARGV[4] the most rows to
-- return for one filter, ARGV[5] the most keys to look at in all, so no call
-- blocks the server for long. Returns head and oldest, then for each filter
-- whether its range ended, the last key looked at, how many keys follow, and
-- those keys visible at the revision, each with its expiration after a tab
-- when it has one. A filter the budget doesn't reach comes back not ended,
-- at the key it started after, with nothing found.
local fs, afters = cjson.decode(ARGV[1]), cjson.decode(ARGV[2])
local rev, n, budget = tonumber(ARGV[3]), tonumber(ARGV[4]), tonumber(ARGV[5])
local h, o = head(), oldest()
local out = {tostring(h), tostring(o)}
if rev > h or rev < o then return out end
for i, f in ipairs(fs) do
  local after = afters[i]
  local found = {}
  local last, ended = after, false
  if budget > 0 then
    local k = exactKey(f)
    if k then
      local v = k > after and visibleAt(versions(k), rev)
      if v then found[1] = entry(k, v[3], v[4]) end
      last, ended = k, true
      budget = budget - 1
    else
      local seen = 0
      last, ended = scan(f, after, budget, function(key)
        seen = seen + 1
        if matches(f, key) then
          local v = visibleAt(versions(key), rev)
          if v then found[#found + 1] = entry(key, v[3], v[4]) end
        end
        return #found >= n
      end)
      budget = budget - seen
      if #found >= n then ended = false end
    end
  end
  out[#out + 1] = ended and '1' or '0'
  out[#out + 1] = last
  out[#out + 1] = tostring(#found)
  for _, key in ipairs(found) do out[#out + 1] = key end
end
return out
