-- Each rule supplies a trusted prefix through RDS metadata. Never infer a
-- sandbox from request headers, cookies or a previous request on this connection.
local limit = 256 * 1024
local namespace = "envoy.filters.http.lua"

local function mounted(value, prefix)
  if value:sub(1, 1) ~= "/" or value:sub(2, 2) == "/" or value:find("\\", 1, true) then
    return true
  end
  local path = value:match("^[^?#]*")
  return path == prefix or path:sub(1, #prefix + 1) == prefix .. "/"
end

local function redirect(headers, prefix, host)
  local status = headers:get(":status")
  if status ~= "301" and status ~= "302" and status ~= "303"
    and status ~= "307" and status ~= "308" then return end
  local location = headers:get("location")
  if not location then return end
  local authority, rest = location:match("^https?://([^/?#]+)(/.*)$")
  if authority then
    if authority:lower() ~= host and authority:lower() ~= host .. ":443" then return end
    location = rest
  end
  if not mounted(location, prefix) then headers:replace("location", prefix .. location) end
end

-- Set-Cookie cannot be comma-split (Expires can contain commas). Browsers
-- derive an omitted Path from the public request URL. __Host- requires Path=/.
local function scopeCookies(headers, prefix)
  local count = headers:getNumValues("set-cookie")
  if count == 0 then return end
  local values, changed = {}, false
  for i = 0, count - 1 do
    local value = headers:getAtIndex("set-cookie", i)
    if not value:lower():match("^%s*__host%-") then
      value = value:gsub("(;%s*[Pp][Aa][Tt][Hh]%s*=%s*)(/[^;]*)", function(key, path)
        if mounted(path, prefix) then return key .. path end
        changed = true
        return key .. prefix .. path
      end)
    end
    values[i + 1] = value
  end
  if changed then
    headers:remove("set-cookie")
    for _, value in ipairs(values) do headers:add("set-cookie", value) end
  end
end

local attributes = {src=true, href=true, action=true, formaction=true, poster=true}
local raw = {script=true, style=true, title=true, textarea=true, iframe=true,
             xmp=true, noembed=true, noframes=true, noscript=true}

-- Insert only the prefix at literal attribute value boundaries. Avoid
-- serializing the page, evaluating scripts or changing text and comments.
-- Abandon the edit on ambiguous markup or an excessive number of insertions.
local function html(page, prefix)
  local lower = page:lower()
  local parts, start, pos = {}, 1, 1
  while true do
    local open = page:find("<", pos, true)
    if not open then break end
    if page:sub(open, open+3) == "<!--" then
      local close = page:find("-->", open+4, true)
      if not close then return page end
      pos = close+3
    elseif lower:find("^<!%[cdata%[", open) then
      local close = page:find("]]>", open+9, true)
      if not close then return page end
      pos = close+3
    else
      local _, last, tag = lower:find("^<([a-z][^%s/>]*)", open)
      if not tag then
        pos = open+1
      else
        if tag == "plaintext" then break end
        pos = last+1
        while true do
          pos = page:match("^%s*()", pos)
          if page:sub(pos,pos) == ">" then pos = pos+1; break end
          if page:sub(pos,pos+1) == "/>" then pos = pos+2; break end
          local _, stop, key = lower:find("^([^%s/>=]+)%s*", pos)
          if not key then return page end
          pos = stop+1
          if page:sub(pos,pos) == "=" then
            pos = page:match("^%s*()", pos+1)
            local quote = page:sub(pos,pos)
            local first, after = pos
            if quote == '"' or quote == "'" then
              first = pos+1
              after = page:find(quote, first, true)
              if not after then return page end
              pos = after+1
            else
              after = page:find("[%s>]", pos)
              if not after or after == first then return page end
              pos = after
            end
            if attributes[key] and page:sub(first,first) == "/" and
                not mounted(page:sub(first, after-1), prefix) then
              if #parts >= 4096 then return page end
              parts[#parts+1] = page:sub(start, first-1)
              start = first
            end
          end
        end
        if raw[tag] then
          local _, close = lower:find("</" .. tag .. "[%s/>]", pos)
          if not close then return page end
          pos = close+1
        end
      end
    end
  end
  if #parts == 0 then return page end
  parts[#parts+1] = page:sub(start)
  return table.concat(parts, prefix)
end

local function noTransform(headers)
  return (headers:get("cache-control") or ""):lower():find("no-transform", 1, true)
end

function envoy_on_request(handle)
  local h = handle:headers()
  if h:get(":method") ~= "GET" or h:get("range") or noTransform(h) then return end
  handle:streamInfo():dynamicMetadata():set(namespace, "can_transform", true)
  local encoding = (h:get("accept-encoding") or ""):lower()
  if (h:get("accept") or ""):lower():find("text/html", 1, true)
    and not encoding:find("identity", 1, true) and not encoding:find("*", 1, true) then
    h:replace("accept-encoding", "identity")
  end
end

local function rewritePage(handle, h, prefix)
  local info = handle:streamInfo():dynamicMetadata():get(namespace)
  if not info or not info.can_transform or h:get(":status") ~= "200" then return end
  local kind = (h:get("content-type") or ""):lower()
  if kind:match("^%s*([^;%s]+)") ~= "text/html" or noTransform(h)
    or h:get("content-disposition") or h:get("content-range") or h:get("trailer")
    or h:get("content-md5") or h:get("content-digest") or h:get("digest")
    or h:get("signature") or h:get("repr-digest") then return end
  local encoding = (h:get("content-encoding") or "identity"):lower()
  if encoding ~= "identity" then return end
  local charset = kind:match("charset%s*=%s*[\"']?([^;%s\"']+)")
  if charset and charset ~= "utf-8" and charset ~= "us-ascii" then return end
  local size = tonumber(h:get("content-length") or "")
  if size and (size > limit or size == 0) then return end

  -- Bound memory even for chunked responses. Once over budget restore the
  -- original bytes immediately and let the rest of the stream pass through.
  h:remove("content-length")
  h:remove("etag")
  h:remove("last-modified")
  h:remove("accept-ranges")
  local chunks, total, last = {}, 0, nil
  for chunk in handle:bodyChunks() do
    local n = chunk:length()
    if total+n > limit or #chunks >= 1024 then
      if total > 0 then chunk:setBytes(table.concat(chunks) .. chunk:getBytes(0,n)) end
      return
    end
    if n > 0 then
      chunks[#chunks+1] = chunk:getBytes(0,n)
      chunk:setBytes("")
      total = total+n
    end
    last = chunk
  end
  if last and total > 0 then
    local page = table.concat(chunks)
    local ok, result = pcall(html, page, prefix)
    last:setBytes(ok and result or page)
  end
end

function envoy_on_response(handle)
  local metadata = handle:metadata()
  local prefix = metadata:get("prefix")
  if not prefix then return end
  local h = handle:headers()
  if rewrite_redirects then redirect(h, prefix, metadata:get("public_host")) end
  scopeCookies(h, prefix)
  rewritePage(handle, h, prefix)
end
