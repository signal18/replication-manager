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
const PAGE_SIZE = 3 // cards per page: one row of the 3-column grid

const VIEWED_KEY = 'news-viewed' // sessionStorage: the cards already counted this browser session
const kindColor = { blog: 'blue', release: 'green', ad: 'purple', cloud18: 'purple', mariadb: 'teal' }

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
  const [page, setPage] = useState(0)
  const pages = Math.max(1, Math.ceil(cards.length / PAGE_SIZE))
  const current = Math.min(page, pages - 1)
  const pageCards = cards.slice(current * PAGE_SIZE, current * PAGE_SIZE + PAGE_SIZE)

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
          <Text as='span'>{panel?.title || 'News'}</Text>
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
        <Box>
        <Flex className={styles.newsList}>
          {pageCards.map((card) => {
            const link = safeLink(card.link)
            const image = safeImage(card.image)
            const isUnread = !readIds.includes(card.id)
            // a sponsored card is always shown as sponsored, its sponsor as its badge, never as Signal18's
            const isSponsor = card.kind === 'sponsor'
            return (
              <Box
                key={card.id}
                data-news-id={card.id}
                ref={(el) => (cardRefs.current[card.id] = el)}
                className={`${styles.newsCard} ${isUnread ? styles.newsUnread : ''} ${isSponsor ? styles.newsSponsor : ''}`}>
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
                      card.kind && <TagPill size='sm' colorScheme={kindColor[card.kind] || 'gray'} text={card.kind} />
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
        {pages > 1 && (
          <HStack spacing='2' justify='center' mt='2'>
            <Button size='xs' variant='ghost' aria-label='Previous page' isDisabled={current === 0} onClick={() => setPage(current - 1)}>
              <HiChevronLeft />
            </Button>
            <Text as='span' fontSize='xs'>
              {current + 1} / {pages}
            </Text>
            <Button size='xs' variant='ghost' aria-label='Next page' isDisabled={current >= pages - 1} onClick={() => setPage(current + 1)}>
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
