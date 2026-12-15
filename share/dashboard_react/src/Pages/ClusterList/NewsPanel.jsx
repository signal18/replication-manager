import React, { useEffect, useMemo, useRef, useState } from 'react'
import { Box, Button, Flex, HStack, Image, Link, Text } from '@chakra-ui/react'
import { HiChevronLeft, HiChevronRight, HiExternalLink } from 'react-icons/hi'
import AccordionComponent from '../../components/AccordionComponent'
import TagPill from '../../components/TagPill'
import { localApi } from '../../services/apiHelper'
import styles from './styles.module.scss'

// The News panel (server/server_news.go): Signal18 blog posts and announcements, served by
// /api/news from the panel shipped in replication-manager or a newer one the back office delivers.
// Everything is rendered as text (never HTML); the images are the data URIs of the JSON, so the
// browser fetches nothing; links open in a new tab without referrer or opener.

const READ_KEY = 'news-read' // the ids of the cards this browser has read
const OPEN_KEY = 'news-open' // the panel left open or closed
const MAX_READ_IDS = 200
// One row of three columns: Signal18 (our posts, offers, announcements), MariaDB, PostgreSQL. The
// row shown advances every ROW_INTERVAL ms while the panel is open (arrows to move by hand).
const LANES = [
  { key: 'cloud18', title: 'Signal18' },
  { key: 'mariadb', title: 'MariaDB' },
  { key: 'postgresql', title: 'PostgreSQL' }
]
const laneOf = (kind) => (kind === 'mariadb' || kind === 'postgresql' ? kind : 'cloud18')
const laneTitle = Object.fromEntries(LANES.map((l) => [l.key, l.title]))
const laneColor = { cloud18: 'blue', mariadb: 'teal', postgresql: 'cyan' }
const ROW_INTERVAL = 10000

const VIEWED_KEY = 'news-viewed' // sessionStorage: the cards already counted this browser session

// A view is counted once per card per browser session: the card on screen while the panel is open.
// The server counts distinct users per card per day, counts only (POST /api/news/views).
const loadViewed = () => {
  try {
    return new Set(JSON.parse(sessionStorage.getItem(VIEWED_KEY)) || [])
  } catch (e) {
    return new Set()
  }
}
const viewed = loadViewed()
let pendingViews = new Set()
let viewsTimer = null
const flushViews = () => {
  viewsTimer = null
  const cards = Array.from(pendingViews).slice(0, 20)
  pendingViews = new Set()
  if (cards.length === 0) return
  cards.forEach((id) => viewed.add(id))
  try {
    sessionStorage.setItem(VIEWED_KEY, JSON.stringify(Array.from(viewed).slice(-200)))
  } catch (e) {
    // storage refused: counted again at most once per page load
  }
  localApi.post('news/views', { cards }).catch(() => {})
}
const queueView = (id) => {
  if (!id || viewed.has(id) || pendingViews.has(id)) return
  pendingViews.add(id)
  if (!viewsTimer) viewsTimer = setTimeout(flushViews, 1500)
}

const loadJSON = (key, fallback) => {
  try {
    const v = JSON.parse(localStorage.getItem(key))
    return v ?? fallback
  } catch (e) {
    return fallback
  }
}

const saveJSON = (key, value) => {
  try {
    localStorage.setItem(key, JSON.stringify(value))
  } catch (e) {
    // private window or storage refused: the read state lasts this page only
  }
}

// only https links are served (the server refuses any other); checked again here
const safeLink = (link) => (typeof link === 'string' && link.startsWith('https://') ? link : null)
const safeImage = (img) =>
  typeof img === 'string' && /^data:image\/(png|jpeg|webp);base64,/i.test(img) ? img : null

function NewsPanel({ enabled }) {
  const [panel, setPanel] = useState(null)
  const [readIds, setReadIds] = useState(() => loadJSON(READ_KEY, []))
  const [isOpen, setIsOpen] = useState(() => loadJSON(OPEN_KEY, null))

  useEffect(() => {
    if (!enabled) {
      setPanel(null)
      return
    }
    let cancelled = false
    localApi
      .get('news')
      .then(({ data, status }) => {
        if (!cancelled && status === 200 && data && data.panel) setPanel(data.panel)
      })
      .catch(() => {})
    return () => {
      cancelled = true
    }
  }, [enabled])

  const cards = useMemo(() => (Array.isArray(panel?.cards) ? panel.cards : []), [panel])
  const unread = cards.filter((c) => !readIds.includes(c.id))
  // open while a card is unread, unless the user closed it
  const open = isOpen === null ? unread.length > 0 : isOpen
  const cardRefs = useRef({})
  const [row, setRow] = useState(0)
  const [paused, setPaused] = useState(false)
  const lanes = useMemo(() => LANES.map((l) => ({ ...l, cards: cards.filter((c) => laneOf(c.kind) === l.key) })), [cards])
  const rows = Math.max(1, ...lanes.map((l) => l.cards.length))
  const current = row % rows
  const rowCards = lanes.map((l) => (l.cards.length ? l.cards[current % l.cards.length] : null))
  // the next row every ROW_INTERVAL while open, not while the pointer is on the panel
  useEffect(() => {
    if (!open || paused || rows < 2) return
    const t = setInterval(() => setRow((r) => (r + 1) % rows), ROW_INTERVAL)
    return () => clearInterval(t)
  }, [open, paused, rows])

  // the cards on screen while the panel is open are counted as seen (once per session)
  useEffect(() => {
    if (!enabled || !open || cards.length === 0 || typeof IntersectionObserver === 'undefined') return
    const observer = new IntersectionObserver(
      (entries) => entries.forEach((e) => e.isIntersecting && queueView(e.target.dataset.newsId)),
      { threshold: 0.5 }
    )
    Object.values(cardRefs.current).forEach((el) => el && observer.observe(el))
    return () => observer.disconnect()
  }, [enabled, open, cards, current])

  if (!enabled || cards.length === 0) return null

  const markRead = (ids) => {
    // only the ids of the cards still shown are kept, at most MAX_READ_IDS
    const shown = new Set(cards.map((c) => c.id))
    const next = Array.from(new Set([...readIds.filter((id) => shown.has(id)), ...ids])).slice(-MAX_READ_IDS)
    setReadIds(next)
    saveJSON(READ_KEY, next)
  }

  const toggle = () => {
    setIsOpen(!open)
    saveJSON(OPEN_KEY, !open)
  }

  return (
    <AccordionComponent
      heading={
        <HStack spacing='2'>
          <Text as='span'>{panel?.title || 'Partner News'}</Text>
          {unread.length > 0 && <TagPill colorScheme='red' text={`${unread.length} new`} />}
        </HStack>
      }
      isOpen={open}
      onToggle={toggle}
      headerActions={
        unread.length > 0 && open ? (
          <Button size='xs' variant='outline' onClick={() => markRead(cards.map((c) => c.id))}>
            Mark all read
          </Button>
        ) : null
      }
      body={
        <Box onMouseEnter={() => setPaused(true)} onMouseLeave={() => setPaused(false)}>
        <Flex className={styles.newsList}>
          {rowCards.map((card, i) => {
            if (!card) return <Box key={'empty-' + LANES[i].key} className={styles.newsEmpty} />
            const link = safeLink(card.link)
            const image = safeImage(card.image)
            const isUnread = !readIds.includes(card.id)
            // a sponsored card is always shown as sponsored, its sponsor as its badge, never as Signal18's
            const isSponsor = card.kind === 'sponsor'
            const isExclusive = card.kind === 'exclusive'
            return (
              <Box
                key={card.id}
                data-news-id={card.id}
                ref={(el) => (cardRefs.current[card.id] = el)}
                className={`${styles.newsCard} ${isUnread ? styles.newsUnread : ''} ${isSponsor ? styles.newsSponsor : ''} ${isExclusive ? styles.newsExclusive : ''}`}>
                {image && <Image src={image} alt='' className={styles.newsImage} />}
                <Box className={styles.newsBody}>
                  <HStack spacing='2' mb='1'>
                    {isSponsor ? (
                      <>
                        <TagPill size='sm' colorScheme='orange' text={card.sponsor_label || 'Sponsor'} />
                        <Text as='span' fontSize='xs' className={styles.newsDate}>
                          Sponsored
                        </Text>
                      </>
                    ) : (
                      <>
                        {/* every card names its source, ours included: Signal18, MariaDB, PostgreSQL */}
                        <TagPill size='sm' colorScheme={laneColor[laneOf(card.kind)]} text={laneTitle[laneOf(card.kind)]} />
                        {isExclusive && <TagPill size='sm' colorScheme='orange' text='★ Exclusive' />}
                      </>
                    )}
                    {card.date && (
                      <Text as='span' fontSize='xs' className={styles.newsDate}>
                        {card.date}
                      </Text>
                    )}
                  </HStack>
                  <Text fontWeight='bold' className={styles.newsTitle}>
                    {card.title}
                  </Text>
                  {card.text && (
                    <Text fontSize='sm' className={styles.newsText}>
                      {card.text}
                    </Text>
                  )}
                  {link && (
                    <Link
                      href={link}
                      rel='noopener noreferrer'
                      target='_blank'
                      onClick={() => markRead([card.id])}
                      className={styles.newsLink}>
                      <HStack as='span' spacing='1'>
                        <Text as='span'>{card.cta || 'Read more'}</Text>
                        <HiExternalLink />
                      </HStack>
                    </Link>
                  )}
                </Box>
              </Box>
            )
          })}
        </Flex>
        {rows > 1 && (
          <HStack spacing='2' justify='center' mt='2'>
            <Button size='xs' variant='ghost' aria-label='Previous' onClick={() => setRow((current - 1 + rows) % rows)}>
              <HiChevronLeft />
            </Button>
            <Text as='span' fontSize='xs'>
              {current + 1} / {rows}
            </Text>
            <Button size='xs' variant='ghost' aria-label='Next' onClick={() => setRow((current + 1) % rows)}>
              <HiChevronRight />
            </Button>
          </HStack>
        )}
        </Box>
      }
    />
  )
}

export default NewsPanel
