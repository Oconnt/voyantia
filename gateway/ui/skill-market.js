(() => {
  const dialog = $("marketDialog");
  let lastQuery = "", page = 1, searchRequest, previewRequest, draft;

  function visitLink(link, url) {
    link.hidden = !url;
    if (url) link.href = url;
  }

  async function search(query, requestedPage) {
    query = query.trim();
    if (!query) { $("marketQuery").focus(); return; }
    searchRequest?.abort();
    const controller = new AbortController();
    searchRequest = controller;
    lastQuery = query;
    $("marketStatus").textContent = "正在搜索 SkillsMP…";
    $("marketPages").hidden = true;
    $("marketResults").replaceChildren();
    try {
      const params = new URLSearchParams({q:query, page:requestedPage});
      const results = await request("GET", null, "/v1/dashboard/market/search?" + params, controller.signal);
      if (controller.signal.aborted) return;
      page = results.pagination.page;
      for (const skill of results.skills) {
        const card = $("marketCard").content.firstElementChild.cloneNode(true);
        card.querySelector("h3").textContent = skill.name;
        card.querySelector(".market-meta").textContent = skill.author + " · ★ " + skill.stars.toLocaleString();
        card.querySelector("p").textContent = skill.description;
        visitLink(card.querySelector(".market-detail"), skill.skillUrl);
        visitLink(card.querySelector(".market-source"), skill.githubUrl);
        const preview = card.querySelector("button");
        preview.disabled = !skill.githubUrl;
        preview.onclick = () => openPreview(skill);
        $("marketResults").append(card);
      }
      $("marketStatus").textContent = results.skills.length ? "本页 " + results.skills.length + " 项技能" : "没有匹配的技能，请更换关键词。";
      $("marketPage").textContent = "第 " + page + " 页";
      $("marketPrev").disabled = page <= 1;
      $("marketNext").disabled = !results.pagination.hasNext;
      $("marketPages").hidden = page === 1 && !results.pagination.hasNext;
    } catch (error) {
      if (!controller.signal.aborted) $("marketStatus").textContent = error.message;
    }
  }

  async function openPreview(skill) {
    const controller = new AbortController();
    previewRequest = controller;
    draft = null;
    $("marketInstall").disabled = true;
    $("marketDocument").hidden = true;
    $("marketDocument").textContent = "";
    $("marketPreviewTitle").textContent = skill.name + " · SKILL.md";
    $("marketPreviewStatus").textContent = "正在读取 GitHub 来源…";
    dialog.showModal();
    try {
      const params = new URLSearchParams({source:skill.githubUrl});
      const doc = await request("GET", null, "/v1/dashboard/market/preview?" + params, controller.signal);
      if (controller.signal.aborted) return;
      if (!data) await refresh();
      if (controller.signal.aborted) return;
      draft = {source:doc.document, revision:data.config.revision};
      $("marketDocument").textContent = doc.document;
      $("marketDocument").hidden = false;
      const installed = Object.hasOwn(data.config.documents || {}, doc.name);
      $("marketPreviewStatus").textContent = installed ? "已安装同名技能。" : "";
      $("marketInstall").disabled = installed;
    } catch (error) {
      if (!controller.signal.aborted) $("marketPreviewStatus").textContent = error.message;
    }
  }

  $("marketInstall").onclick = async () => {
    if (!draft) return;
    const current = draft;
    $("marketInstall").disabled = true;
    $("marketPreviewStatus").textContent = "正在安装…";
    try {
      await change("install_document", {document:current.source}, current.revision);
      if (current !== draft) return;
      dialog.close();
      location.hash = "tab-skills";
      notice("已安装市场技能");
    } catch (error) {
      if (current !== draft) return;
      $("marketPreviewStatus").textContent = error.message;
      $("marketInstall").disabled = false;
    }
  };
  $("marketClose").onclick = () => dialog.close();
  dialog.addEventListener("close", () => { previewRequest?.abort(); draft = null; });
  $("marketSearch").onsubmit = event => {
    event.preventDefault();
    search($("marketQuery").value, 1);
  };
  $("marketPrev").onclick = () => search(lastQuery, page - 1);
  $("marketNext").onclick = () => search(lastQuery, page + 1);
  function enterMarket() {
    if (location.hash === "#tab-skills-market" && !lastQuery) search($("marketQuery").value, 1);
    if (location.hash !== "#tab-skills-market" && dialog.open) dialog.close();
  }
  window.addEventListener("hashchange", enterMarket);
  enterMarket();
})();
