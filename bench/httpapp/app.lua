-- Routes for load testing over real HTTP. They mirror the workloads in
-- internal/appmgr/bench_test.go so in-process and over-the-wire numbers can be
-- compared.

app.get("/hello", function(req) return "hello" end)

-- html builder: 100 list items, classes and escaping
app.get("/page", function(req)
    local rows = {}
    for i = 1, 100 do rows[i] = i end
    return html.page {
        title = "Bench",
        html.ul(html.each(rows, function(i)
            return html.li { class = html.classes("row", { odd = i % 2 == 1 }), "item ", i }
        end)),
    }
end)

-- table building plus JSON encoding: 100 small objects
app.get("/json", function(req)
    local items = {}
    for i = 1, 100 do items[i] = { id = i, name = "item " .. i, tags = { "a", "b" } } end
    return json({ items = items })
end)

-- pure VM speed: recursive calls and arithmetic, no Go calls
app.get("/cpu", function(req)
    local function fib(n) if n < 2 then return n end return fib(n - 1) + fib(n - 2) end
    return tostring(fib(22))
end)
