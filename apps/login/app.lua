-- A login demo: password hashing, sessions and CSRF protection working together.
--
--   hoosier serve -app apps/login                          (Chrome, Firefox)
--   hoosier serve -app apps/login -insecure-cookies        (Safari, plain http)
--
-- Sign in as demo / correct horse battery staple.
--
-- A real application keeps its users in a database (the db module) and stores
-- the hash that password.hash returns. This demo has one user, so its hash is
-- made the first time it is needed in each Lua state: password.hash cannot run
-- while app.lua is loading, and the states do not share variables.

local DEMO_USER = "demo"
local DEMO_PASSWORD = "correct horse battery staple"

local demo_hash
local function stored_hash(name)
    if name ~= DEMO_USER then
        return nil -- unknown user: password.verify still does the same amount of work
    end
    if not demo_hash then
        demo_hash = password.hash(DEMO_PASSWORD)
    end
    return demo_hash
end

-- Sessions live on the server; the browser only holds an opaque id. The CSRF
-- token check is on by default: every POST from a signed-in visitor must carry
-- the token that html.csrf_field(req) puts into a form.
app.use(session.middleware { idle = 1800, absolute = 8 * 3600 })

local function page(title, ...)
    return html.page {
        title = title,
        html.h1(title),
        html.nav(
            html.a({ href = "/" }, "Home"), " | ",
            html.a({ href = "/account" }, "Account")),
        ...
    }
end

local function login_form(req, message)
    return html.form({ method = "post", action = "/login" },
        message and html.p({ role = "alert" }, message) or nil,
        html.csrf_field(req),
        html.p(html.label("Name ",
            html.input({ name = "name", type = "text", autocomplete = "username", required = true }))),
        html.p(html.label("Password ",
            html.input({ name = "password", type = "password", autocomplete = "current-password", required = true }))),
        html.button({ type = "submit" }, "Sign in"))
end

local function logout_form(req)
    return html.form({ method = "post", action = "/logout" },
        html.csrf_field(req),
        html.button({ type = "submit" }, "Sign out"))
end

app.get("/", function(req)
    local user = req.session.user
    if user then
        return page("Home",
            html.p("Signed in as ", html.strong(user), "."),
            logout_form(req))
    end
    return page("Home",
        html.p("You are not signed in."),
        html.p(html.a({ href = "/login" }, "Sign in")),
        html.p("Demo account: ", html.code(DEMO_USER), " / ", html.code(DEMO_PASSWORD)))
end)

-- Showing the form asks for a CSRF token, which gives the visitor a session
-- to keep it in (so a visitor who opens this page costs one small session).
app.get("/login", function(req)
    if req.session.user then
        return res.redirect("/", 303)
    end
    return page("Sign in", login_form(req))
end)

app.post("/login", function(req)
    local name = req.form.name or ""
    local pw = req.form.password or ""

    local ok = false
    if #name <= 64 and #pw <= 1024 then
        ok = password.verify(pw, stored_hash(name))
    end
    if not ok then
        -- One message for every failure: it must not say which part was wrong.
        return res.html(page("Sign in", login_form(req, "Wrong name or password.")), 401)
    end

    -- A new id at every change of privilege defeats session fixation. renew
    -- also drops the old CSRF token; the next page shows a fresh one.
    session.renew(req)
    req.session.user = name
    return res.redirect("/", 303)
end)

app.get("/account", function(req)
    local user = req.session.user
    if not user then
        return res.redirect("/login", 303)
    end
    return page("Account",
        html.p("Signed in as ", html.strong(user), "."),
        html.p("Nickname: ", req.session.nickname or "(none)"), -- escaped by the html builder
        html.form({ method = "post", action = "/nickname" },
            html.csrf_field(req),
            html.p(html.label("New nickname ",
                html.input({ name = "nickname", type = "text", maxlength = 40 }))),
            html.button({ type = "submit" }, "Save")),
        logout_form(req))
end)

app.post("/nickname", function(req)
    if not req.session.user then
        return res.redirect("/login", 303)
    end
    local nick = req.form.nickname or ""
    if #nick > 40 then
        return res.text("Nickname too long", 400)
    end
    req.session.nickname = nick
    return res.redirect("/account", 303)
end)

app.post("/logout", function(req)
    session.destroy(req)
    return res.redirect("/login", 303)
end)
