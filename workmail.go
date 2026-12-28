package main

import (
	"regexp"
	"strings"
)

/*
   ======================================================================
   COMPANY ADDRESSES ONLY
   ----------------------------------------------------------------------
   A new account needs the address of a company. Free mail services, the
   mail of internet providers and throw-away addresses are refused, with a
   password as well as with Google or GitHub. Accounts that exist already
   keep working, whatever their address is.
   ======================================================================
*/

const errPublicMail = userError("please use your company email; addresses of public mail services such as Gmail or Outlook are not accepted")

// Services with an address in many countries: yahoo.com, yahoo.co.uk, hotmail.fr …
var publicFamilies = regexp.MustCompile(`(^|\.)(gmail|googlemail|yahoo|ymail|hotmail|outlook|live|msn|aol|gmx|yandex|protonmail)(\.[a-z]{2,3}){1,2}$`)

var publicMail = func() map[string]bool {
	m := map[string]bool{}
	for _, d := range strings.Fields(`
		icloud.com me.com mac.com passport.com rocketmail.com myyahoo.com aim.com verizon.net
		proton.me pm.me tutanota.com tutanota.de tutamail.com tuta.io tuta.com keemail.me hushmail.com hush.com
		zohomail.com zohomail.eu zohomail.in fastmail.com fastmail.fm hey.com mailfence.com posteo.de posteo.net mailbox.org
		disroot.org riseup.net runbox.com startmail.com skiff.com duck.com privaterelay.appleid.com mozmail.com
		simplelogin.com simplelogin.co aleeas.com anonaddy.com anonaddy.me addy.io passmail.net passinbox.com
		users.noreply.github.com
		mail.com email.com usa.com post.com europe.com asia.com consultant.com engineer.com techie.com myself.com
		dr.com iname.com inbox.com lycos.com excite.com juno.com netzero.net rediffmail.com rediff.com sify.com
		ya.ru mail.ru inbox.ru list.ru bk.ru internet.ru rambler.ru lenta.ru ukr.net i.ua meta.ua bigmir.net
		qq.com foxmail.com 163.com 126.com yeah.net sina.com sina.cn sohu.com aliyun.com 139.com 189.cn
		naver.com hanmail.net daum.net nate.com kakao.com docomo.ne.jp ezweb.ne.jp softbank.ne.jp nifty.com
		web.de t-online.de freenet.de arcor.de email.de online.de
		orange.fr wanadoo.fr free.fr laposte.net sfr.fr neuf.fr bbox.fr
		libero.it virgilio.it tiscali.it alice.it tin.it tim.it
		terra.com.br uol.com.br bol.com.br ig.com.br terra.es telefonica.net
		seznam.cz centrum.cz email.cz wp.pl o2.pl onet.pl interia.pl op.pl abv.bg mail.bg freemail.hu citromail.hu azet.sk
		telenet.be skynet.be ziggo.nl kpnmail.nl planet.nl home.nl hetnet.nl xs4all.nl bluewin.ch
		btinternet.com virginmedia.com ntlworld.com sky.com talktalk.net blueyonder.co.uk tiscali.co.uk
		comcast.net att.net sbcglobal.net bellsouth.net cox.net charter.net earthlink.net optonline.net
		rogers.com shaw.ca sympatico.ca bigpond.com optusnet.com.au
		walla.com walla.co.il nana.co.il nana10.co.il 012.net.il 013.net 013net.net 014.net.il 015.net.il 017.net.il 018.net.il
		netvision.net.il bezeqint.net zahav.net.il barak.net.il inter.net.il actcom.co.il smile.net.il hotmail.co.il
		mailinator.com guerrillamail.com guerrillamail.net guerrillamail.org guerrillamail.biz guerrillamailblock.com grr.la sharklasers.com
		10minutemail.com 10minutemail.net 20minutemail.com temp-mail.org temp-mail.io tempmail.com tempmail.net tempmailo.com tempail.com
		yopmail.com yopmail.fr yopmail.net maildrop.cc getnada.com nada.email dispostable.com trashmail.com trashmail.de
		throwawaymail.com fakeinbox.com mailnesia.com mintemail.com mohmal.com emailondeck.com moakt.com spamgourmet.com
		mytemp.email burnermail.io discard.email mailcatch.com tempr.email inboxkitten.com 1secmail.com 1secmail.net 1secmail.org
	`) {
		m[d] = true
	}
	return m
}()

// isPublicMail reports whether the address belongs to a service where anyone can get one.
func isPublicMail(email string) bool {
	d := strings.TrimRight(strings.ToLower(strings.TrimSpace(email[strings.LastIndex(email, "@")+1:])), ".")
	if publicFamilies.MatchString(d) {
		return true
	}
	for d != "" { // also a name below it, as in x.mailinator.com
		if publicMail[d] {
			return true
		}
		_, d, _ = strings.Cut(d, ".")
	}
	return false
}
