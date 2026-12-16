-- GCRA in one atomic step, using the server clock (see docs/03-algorithms.md).
-- KEYS[1] = bucket key
-- ARGV[1] = T (emission interval, µs), ARGV[2] = tau (burst tolerance, µs),
-- ARGV[3] = cost (already normalised to 1..burst+1 by the caller)
-- Returns {allowed (0|1), remaining, retry_after_us, reset_after_us}
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local T, tau, cost = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])

local tat = tonumber(redis.call('GET', KEYS[1]) or now)
if tat < now then tat = now end

local new = tat + T * cost
local allowAt = new - tau
if allowAt > now then
  return {0, 0, allowAt - now, tat - now}
end

redis.call('SET', KEYS[1], new, 'PX', math.ceil((new - now) / 1000))
return {1, math.floor((now - allowAt) / T), 0, new - now}
