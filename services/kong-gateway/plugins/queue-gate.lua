-- queue-gate.lua
-- Virtual waiting-room backstop (inert unless QUEUE_GATE_ARMED is "true").
--
-- One event is queued: the ticket QUEUE_TICKET_ID and its seating plans
-- QUEUE_PLAN_IDS. A purchase write for anything else passes. The rule fails
-- closed: a write is let through without a pass only when every ticket and plan
-- id it names is a plain UUID that is not queued. Anything the gate cannot read
-- with certainty (a default value, an escaped string, an unknown shape) needs a
-- pass, so narrowing the gate opens no way round it.
--
-- A purchase write for the queued event must carry a qq_pass cookie of the form <b64>.<sig>, where
-- sig is base64url(HMAC-SHA256(QUEUE_HMAC_SECRET, b64)), minted by queue-service.
-- Pass source is the cookie only. Beyond the signature, the pass must be
-- unexpired, for the armed event (QUEUE_EVENT_ID), and issued to the caller:
-- its Sub must equal the sub of the JWT the jwt plugin validated. So this
-- snippet runs in a post-function, after jwt.
--
-- QUEUE_GATE_MODE_PLACEHOLDER is replaced by build.sh with the mode:
--   graphql-purchase : GraphQL bodies that call a field in GATED_FIELDS for
--                      the queued event (scripts/test-build-lint.sh checks each
--                      name still exists in the supergraph's Mutation type)
--   rest-purchase    : REST hold (plan id in the path) and order creation
--                      (ticketId / planId in the body)
--
-- Payment is never gated: a pass that expires mid-checkout must not strand a
-- buyer who already holds seats. Releasing seats is never gated either.
--
-- require() works here only because the gateway image and the helm values
-- set KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES=resty.openssl.hmac.

local mode = "QUEUE_GATE_MODE_PLACEHOLDER"
if "{{QUEUE_GATE_ARMED}}" ~= "true" then return end

local GATED_FIELDS = { "holdSeats", "createSeatedOrder", "createOrder" }

local queued = {}
for id in string.gmatch(string.lower("{{QUEUE_TICKET_ID}},{{QUEUE_PLAN_IDS}}"), "[^,%s]+") do
  queued[id] = true
end

local UUID = "^" .. string.rep("%x", 8) .. "%-" .. string.rep("%x%x%x%x%-", 3) .. string.rep("%x", 12) .. "$"

-- True only when the id certainly names something that is not queued.
local function not_queued(id)
  return type(id) == "string" and id:match(UUID) ~= nil and not queued[id:lower()]
end

-- Just enough of the GraphQL lexer to tell code from comments and strings.
-- Returns nil for text it cannot read.
local function tokenize(src)
  local tokens, i, n = {}, 1, #src
  while i <= n do
    local c = src:sub(i, i)
    if c:match("[ \t\r\n,]") then
      i = i + 1
    elseif src:sub(i, i + 2) == "\239\187\191" then
      i = i + 3
    elseif c == "#" then
      i = src:find("[\r\n]", i) or n + 1
    elseif src:sub(i, i + 2) == '"""' then
      local from = i + 3
      while true do
        local e = src:find('"""', from, true)
        if not e then return nil end
        from = e + 3
        if src:sub(e - 1, e - 1) ~= "\\" then break end
      end
      tokens[#tokens + 1] = { kind = "block" }
      i = from
    elseif c == '"' then
      local j, escaped = i + 1, false
      while true do
        local d = src:sub(j, j)
        if d == "" or d == "\r" or d == "\n" then return nil end
        if d == '"' then break end
        if d == "\\" then escaped = true; j = j + 2 else j = j + 1 end
      end
      -- An escaped string is not decoded here, so its value stays unknown.
      tokens[#tokens + 1] = { kind = "string", value = not escaped and src:sub(i + 1, j - 1) or nil }
      i = j + 1
    elseif c:match("[_%a]") then
      local _, e = src:find("^[_%w]+", i)
      tokens[#tokens + 1] = { kind = "name", value = src:sub(i, e) }
      i = e + 1
    elseif c:match("[%-%d]") then
      local _, e = src:find("^%-?%d*", i)
      local _, fraction = src:find("^%.%d+", e + 1)
      e = fraction or e
      local _, exponent = src:find("^[eE][%+%-]?%d+", e + 1)
      e = exponent or e
      tokens[#tokens + 1] = { kind = "number" }
      i = e + 1
    else
      tokens[#tokens + 1] = { kind = c }
      i = i + 1
    end
  end
  return tokens
end

local read_value

-- Reads "name: value" pairs from tokens[i] up to the closing token.
local function read_pairs(tokens, i, close, depth)
  local found = {}
  while tokens[i] and tokens[i].kind ~= close do
    local key, colon = tokens[i], tokens[i + 1]
    if key.kind ~= "name" or not colon or colon.kind ~= ":" or found[key.value] then return nil end
    local value, after = read_value(tokens, i + 2, depth + 1)
    if not value then return nil end
    found[key.value], i = value, after
  end
  if not tokens[i] then return nil end
  return found, i + 1
end

read_value = function(tokens, i, depth)
  local t = tokens[i]
  if not t or depth > 8 then return nil end
  if t.kind == "$" then
    local name = tokens[i + 1]
    if not name or name.kind ~= "name" then return nil end
    return { var = name.value }, i + 2
  elseif t.kind == "string" then
    return { str = t.value }, i + 1
  elseif t.kind == "{" then
    local object, after = read_pairs(tokens, i + 1, "}", depth)
    if not object then return nil end
    return { object = object }, after
  elseif t.kind == "[" then
    i = i + 1
    while tokens[i] and tokens[i].kind ~= "]" do
      local item, after = read_value(tokens, i, depth + 1)
      if not item then return nil end
      i = after
    end
    if not tokens[i] then return nil end
    return {}, i + 1
  elseif t.kind == "name" or t.kind == "number" or t.kind == "block" then
    return {}, i + 1
  end
  return nil
end

-- The string an argument resolves to, from a literal or the request variables.
-- A variable that was not sent stays unknown even if the document defaults it.
local function resolve(value, variables)
  if value.var then return type(variables) == "table" and variables[value.var] or nil end
  return value.str
end

-- ticketId is required; an absent or JSON-null planId names no plan.
local function order_not_queued(ticket_id, plan_id)
  if plan_id ~= nil and type(plan_id) ~= "userdata" and not not_queued(plan_id) then return false end
  return not_queued(ticket_id)
end

local function field_not_queued(field, args, variables)
  if field == "holdSeats" then
    return args.planId ~= nil and not_queued(resolve(args.planId, variables))
  end
  local input = args.input
  if not input then return false end
  if input.var then
    local sent = resolve(input, variables)
    return type(sent) == "table" and order_not_queued(sent.ticketId, sent.planId)
  end
  local object = input.object
  if not object or not object.ticketId then return false end
  local plan_id = nil
  if object.planId then
    plan_id = resolve(object.planId, variables)
    if plan_id == nil then return false end
  end
  return order_not_queued(resolve(object.ticketId, variables), plan_id)
end

local gated_name = {}
for _, field in ipairs(GATED_FIELDS) do gated_name[field] = true end

local DEFINITION = { query = true, mutation = true, subscription = true, fragment = true }

-- True when the name at tokens[i] is certainly not a field being called.
-- top_level: no brace or parenthesis is open in front of it.
local function not_a_call(tokens, i, top_level)
  local prev, before, after = tokens[i - 1], tokens[i - 2], tokens[i + 1]
  -- An alias or an argument name; an aliased field follows the colon.
  if after and after.kind == ":" then return true end
  if not prev then return false end
  -- A variable or a directive.
  if prev.kind == "$" or prev.kind == "@" then return true end
  -- A fragment spread.
  if prev.kind == "." then
    return before ~= nil and before.kind == "." and tokens[i - 3] ~= nil and tokens[i - 3].kind == "."
  end
  -- The name of an operation or fragment. Inside a selection, "mutation" is
  -- itself a field and the next name is another one.
  return top_level and prev.kind == "name" and DEFINITION[prev.value] == true
    and (not before or before.kind == "}")
end

-- True when one GraphQL operation may buy from the queued event.
local function graphql_needs_pass(query, variables)
  local mentioned = false
  for _, field in ipairs(GATED_FIELDS) do
    if query:find(field, 1, true) then mentioned = true end
  end
  if not mentioned then return false end
  local tokens = tokenize(query)
  if not tokens then return true end
  local braces, parens = 0, 0
  for i, t in ipairs(tokens) do
    if t.kind == "{" then braces = braces + 1
    elseif t.kind == "}" then braces = braces - 1
    elseif t.kind == "(" then parens = parens + 1
    elseif t.kind == ")" then parens = parens - 1
    -- Whole names only; an alias ("buy: createOrder") still names the field.
    elseif t.kind == "name" and gated_name[t.value]
        and not not_a_call(tokens, i, braces == 0 and parens == 0) then
      if not tokens[i + 1] or tokens[i + 1].kind ~= "(" then return true end
      local args = read_pairs(tokens, i + 2, ")", 0)
      if not args or not field_not_queued(t.value, args, variables) then return true end
    end
  end
  return false
end

if mode == "graphql-purchase" then
  if kong.request.get_method() == "OPTIONS" then return end
  -- Parse the JSON instead of searching the raw bytes: the router decodes JSON
  -- escapes before it parses GraphQL, so "hold\u0053eats" is holdSeats to it.
  -- A body Kong cannot decode (not JSON, or larger than the client body
  -- buffer) is refused while armed rather than waved through.
  local body = kong.request.get_body("application/json")
  if type(body) ~= "table" then
    return kong.response.exit(400, { message = "waiting room: GraphQL body must be JSON" })
  end
  local ops = body[1] ~= nil and body or { body }
  local gated = false
  for _, op in ipairs(ops) do
    local query = type(op) == "table" and op.query or nil
    if type(query) ~= "string" then
      -- A hash-only persisted query carries no text to inspect.
      return kong.response.exit(403, { message = "waiting room: query text required" })
    end
    if graphql_needs_pass(query, op.variables) then gated = true end
  end
  if not gated then return end
else
  local plan_id = kong.request.get_path():match("^/api/seating%-plans/([^/]+)/seats/hold$")
  if plan_id then
    if not_queued(plan_id) then return end
  else
    local body = kong.request.get_body("application/json")
    if type(body) == "table" and order_not_queued(body.ticketId, body.planId) then return end
  end
end

local function b64url_decode(s)
  s = s:gsub("-", "+"):gsub("_", "/")
  return ngx.decode_base64(s .. string.rep("=", (4 - #s % 4) % 4))
end

local cookie = "; " .. (kong.request.get_header("Cookie") or "")
local token = cookie:match(";%s*qq_pass=([^;]+)")
if not token then
  return kong.response.exit(403, { message = "waiting room: pass required" })
end
local b64, sig = token:match("^([^%.]+)%.([^%.]+)$")
if not b64 then
  return kong.response.exit(403, { message = "waiting room: malformed pass" })
end
local secret = "{{QUEUE_HMAC_SECRET}}"
if secret == "" then
  -- build.sh refuses to render this; never accept a pass signed with an empty key.
  return kong.response.exit(503, { message = "waiting room unavailable" })
end
local hmac = require("resty.openssl.hmac").new(secret, "sha256")
hmac:update(b64)
local expected = ngx.encode_base64(hmac:final()):gsub("%+", "-"):gsub("/", "_"):gsub("=+$", "")
-- Constant-time compare: length check, then accumulate the byte differences
-- over the whole string (no early return). The sandbox has no bit library, so
-- the accumulator sums absolute differences instead of XOR-ing; it is zero only
-- when every byte matches.
local diff = #expected == #sig and 0 or 1
if diff == 0 then
  for i = 1, #expected do
    diff = diff + math.abs(expected:byte(i) - sig:byte(i))
  end
end
if diff ~= 0 then
  return kong.response.exit(403, { message = "waiting room: invalid pass" })
end

-- The payload is trusted from here on (we signed it), so string patterns are
-- enough; the sandbox blocks require("cjson").
local payload = b64url_decode(b64) or ""
local exp = tonumber(payload:match('"Exp"%s*:%s*(%d+)'))
if not exp or exp <= ngx.time() then
  return kong.response.exit(403, { message = "waiting room: pass expired" })
end
if payload:match('"Eid"%s*:%s*"([^"]*)"') ~= "{{QUEUE_EVENT_ID}}" then
  return kong.response.exit(403, { message = "waiting room: pass is for another event" })
end
local pass_sub = payload:match('"Sub"%s*:%s*"([^"]+)"')
local jwt_token = kong.ctx.shared.authenticated_jwt_token
local jwt_payload = type(jwt_token) == "string" and jwt_token:match("^[^.]+%.([^.]+)%.")
local caller_sub = jwt_payload and (b64url_decode(jwt_payload) or ""):match('"sub"%s*:%s*"([^"]+)"')
if not pass_sub or pass_sub ~= caller_sub then
  return kong.response.exit(403, { message = "waiting room: pass belongs to another account" })
end
